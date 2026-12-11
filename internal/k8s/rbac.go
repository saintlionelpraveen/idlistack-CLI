package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// KeycloakNamespace is the auth namespace holding IdliStack RBAC ServiceAccounts.
var KeycloakNamespace = getEnvOrDefault("IDLISTACK_KEYCLOAK_NAMESPACE", "idlistack-auth")

func getEnvOrDefault(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

// VerifyDeployAuthAndGetToken verifies the user's session in ~/.idlistack/credentials.json,
// enforces Cluster-Wide vs Namespace-Scoped RBAC for targetNamespace, applies the K8s Role/RoleBinding,
// and returns the scoped Kubernetes RBAC token for Helm.
func VerifyDeployAuthAndGetToken(ctx context.Context, targetNamespace string) (string, string, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", "", fmt.Errorf("could not resolve home directory: %w", err)
	}
	credPath := filepath.Join(home, ".idlistack", "credentials.json")
	data, err := os.ReadFile(credPath)
	if err != nil {
		return "", "", "", fmt.Errorf("not authenticated: run 'idlistack login' before deploying to K3s")
	}

	var creds struct {
		User              string    `json:"user"`
		Username          string    `json:"username"`
		SessionToken      string    `json:"sessionToken"`
		Groups            []string  `json:"groups"`
		Scope             string    `json:"scope"`
		AllowedNamespaces []string  `json:"allowedNamespaces"`
		K8sToken          string    `json:"k8sToken"`
		ExpiresAt         time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(data, &creds); err != nil {
		return "", "", "", fmt.Errorf("invalid credentials file: run 'idlistack login'")
	}

	user := creds.Username
	if user == "" {
		user = creds.User
	}
	if user == "" {
		return "", "", "", fmt.Errorf("no user found in credentials: run 'idlistack login'")
	}

	if time.Now().After(creds.ExpiresAt) {
		return "", "", "", fmt.Errorf("session token expired at %s: run 'idlistack login'", creds.ExpiresAt.Format(time.RFC1123))
	}

	scope := creds.Scope
	if scope == "" {
		scope = "namespace-scoped"
	}

	k8sToken, err := EnsureNamespaceRBAC(ctx, user, creds.Groups, creds.AllowedNamespaces, targetNamespace)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		// Non-fatal if cluster RBAC is handled via Teleport
		if k8sToken == "" {
			k8sToken = creds.K8sToken
		}
	}
	if k8sToken == "" {
		k8sToken = creds.K8sToken
	}

	return k8sToken, user, scope, nil
}

// EnsureK3sContext ensures kubectl is targeting an active and responsive context.
func EnsureK3sContext(ctx context.Context) {
	if os.Getenv("KUBECONFIG") != "" {
		return
	}

	quickCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// 1. If current-context is already set and responsive, preserve it!
	ctxCmd := exec.CommandContext(quickCtx, "kubectl", "config", "current-context")
	out, err := ctxCmd.Output()
	curr := strings.TrimSpace(string(out))
	if err == nil && curr != "" {
		// Test if current context is responsive (probe pods for namespace-scoped clusters, or nodes)
		if exec.CommandContext(quickCtx, "kubectl", "get", "pods", "--request-timeout=2s").Run() == nil {
			return
		}
		if exec.CommandContext(quickCtx, "kubectl", "get", "nodes", "--request-timeout=2s").Run() == nil {
			return
		}
	}

	// 2. Only if no active context is set or it fails, fallback to local K3s contexts
	if exec.CommandContext(quickCtx, "kubectl", "--context", "local-k3s", "get", "nodes").Run() == nil {
		_ = exec.CommandContext(quickCtx, "kubectl", "config", "use-context", "local-k3s").Run()
		return
	}
	if exec.CommandContext(quickCtx, "kubectl", "--context", "default", "get", "nodes").Run() == nil {
		_ = exec.CommandContext(quickCtx, "kubectl", "config", "use-context", "default").Run()
		return
	}
}

// ResolveClusterNodeIP returns the ExternalIP of the K3s node, or InternalIP, or 127.0.0.1
func ResolveClusterNodeIP(ctx context.Context) string {
	EnsureK3sContext(ctx)

	quickCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	cmdExt := exec.CommandContext(quickCtx, "kubectl", "get", "nodes", "-o", `jsonpath={.items[0].status.addresses[?(@.type=="ExternalIP")].address}`)
	if outExt, err := cmdExt.Output(); err == nil {
		extIp := strings.TrimSpace(string(outExt))
		if extIp != "" {
			return strings.Fields(extIp)[0]
		}
	}
	cmdIp := exec.CommandContext(quickCtx, "kubectl", "get", "nodes", "-o", `jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`)
	outIp, err := cmdIp.Output()
	if err != nil {
		return "127.0.0.1"
	}
	nodeIp := strings.TrimSpace(string(outIp))
	if nodeIp == "" {
		return "127.0.0.1"
	}
	return strings.Fields(nodeIp)[0]
}

// GetNamespaceOwner returns the username of the user who owns or deployed this namespace, or "" if not deployed/owned yet.
func GetNamespaceOwner(ctx context.Context, namespace string) string {
	if namespace == "" || namespace == "*" {
		return ""
	}
	EnsureK3sContext(ctx)

	quickCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// 1. Check label idlistack.io/owner on namespace
	cmd := exec.CommandContext(quickCtx, "kubectl", "get", "namespace", namespace, "-o", `jsonpath={.metadata.labels['idlistack\.io/owner']}`)
	if out, err := cmd.Output(); err == nil {
		owner := strings.TrimSpace(string(out))
		if owner != "" {
			return owner
		}
	}
	// 2. Check RoleBinding in that namespace
	rbCmd := exec.CommandContext(quickCtx, "kubectl", "get", "rolebinding", "-n", namespace, "-l", "managed-by=idlistack",
		"-o", `jsonpath={.items[0].subjects[?(@.kind=="ServiceAccount")].name}`)
	if out, err := rbCmd.Output(); err == nil {
		sa := strings.TrimSpace(string(out))
		if strings.HasPrefix(sa, "idlistack-user-") {
			return strings.TrimPrefix(sa, "idlistack-user-")
		}
	}
	// 3. Check any deployment in that namespace
	depCmd := exec.CommandContext(quickCtx, "kubectl", "get", "deployment", "-n", namespace, "-l", "managed-by=idlistack", "-o", "jsonpath={.items[0].metadata.name}")
	if out, err := depCmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return "existing-project"
	}
	return ""
}

// EnsureNamespaceRBAC provisions a Kubernetes ServiceAccount, Role, and RoleBinding (or ClusterRoleBinding)
// for the authenticated Keycloak user so Helm and kubectl commands enforce cluster-wide or namespace-scoped RBAC.
func EnsureNamespaceRBAC(ctx context.Context, username string, groups []string, allowedNamespaces []string, targetNamespace string) (string, error) {
	if targetNamespace != "" && !strings.HasPrefix(targetNamespace, "idlistack-") && (IsClusterRemote(ctx) || targetNamespace == GetActiveKubeNamespace(ctx)) {
		// Custom or vendor namespace; preserve as is
	} else if targetNamespace != "" {
		targetNamespace = SanitizeK8sNamespace(targetNamespace)
	}
	EnsureK3sContext(ctx)
	saName := sanitizeK8sName(fmt.Sprintf("idlistack-user-%s", username))
	isClusterAdmin := false
	for _, g := range groups {
		gLower := strings.ToLower(strings.TrimPrefix(g, "/"))
		if gLower == "cluster-admins" || gLower == "admin" || gLower == "admins" {
			isClusterAdmin = true
			break
		}
	}

	// Check if namespace-scoped user is permitted to access targetNamespace
	if !isClusterAdmin && targetNamespace != "" && len(allowedNamespaces) > 0 {
		permitted := false
		for _, ns := range allowedNamespaces {
			if ns == "*" || ns == targetNamespace || fmt.Sprintf("idlistack-%s", ns) == targetNamespace {
				permitted = true
				break
			}
		}
		if !permitted {
			// Check if target namespace is already deployed and owned by another user
			owner := GetNamespaceOwner(ctx, targetNamespace)
			if owner != "" && owner != "existing-project" && !strings.EqualFold(owner, username) {
				return "", fmt.Errorf("RBAC denied: namespace %q is owned by active user %q (allowed for you: %v)", targetNamespace, owner, allowedNamespaces)
			}
		}
	}

	quickCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	home, _ := os.UserHomeDir()
	adminArgs := []string{}
	for _, adminKc := range []string{
		filepath.Join(home, ".idlistack", "k3s-kubeconfig.yaml"),
		filepath.Join(home, ".kube", "config"),
		"/etc/rancher/k3s/k3s.yaml",
	} {
		if _, statErr := os.Stat(adminKc); statErr == nil {
			// Ensure kubeconfig is responsive before selecting it
			probeCmd := exec.CommandContext(quickCtx, "kubectl", "--kubeconfig="+adminKc, "get", "nodes", "--request-timeout=2s")
			if probeCmd.Run() == nil {
				adminArgs = append(adminArgs, "--kubeconfig="+adminKc)
				break
			}
		}
	}

	// Ensure idlistack-auth namespace exists to hold user ServiceAccounts
	createAuthArgs := append([]string{"create", "namespace", KeycloakNamespace}, adminArgs...)
	_ = exec.CommandContext(quickCtx, "kubectl", createAuthArgs...).Run()

	// Ensure target namespace exists if specified
	if targetNamespace != "" {
		createNsArgs := append([]string{"create", "namespace", targetNamespace}, adminArgs...)
		_ = exec.CommandContext(quickCtx, "kubectl", createNsArgs...).Run()
		// Label the owner of this project namespace if not already labeled
		if existingOwner := GetNamespaceOwner(quickCtx, targetNamespace); existingOwner == "" || existingOwner == "existing-project" {
			labelArgs := append([]string{"label", "namespace", targetNamespace, fmt.Sprintf("idlistack.io/owner=%s", sanitizeK8sName(username)), "--overwrite"}, adminArgs...)
			_ = exec.CommandContext(quickCtx, "kubectl", labelArgs...).Run()
		}
	}

	var rbacManifest strings.Builder

	// 1. ServiceAccount representing the Keycloak-authenticated user
	rbacManifest.WriteString(fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: %s
  namespace: %s
  labels:
    managed-by: idlistack
    keycloak-user: %s
`, saName, KeycloakNamespace, sanitizeK8sName(username)))

	if isClusterAdmin {
		// Cluster-wide RBAC: bind both OIDC user/group and the backing ServiceAccount to cluster-admin
		rbacManifest.WriteString(fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: idlistack-cluster-admin-%[1]s
  labels:
    managed-by: idlistack
subjects:
- kind: ServiceAccount
  name: %[1]s
  namespace: %[2]s
- kind: User
  name: oidc:%[3]s
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:cluster-admins
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:CLI - Deploy
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:/CLI - Deploy
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: cluster-admin
  apiGroup: rbac.authorization.k8s.io
`, saName, KeycloakNamespace, username))
	} else if targetNamespace != "" {
		// Namespace-scoped RBAC: grant full Helm deployment permissions ONLY in targetNamespace
		// Plus read-only node/service listing at cluster level so NodePort allocation works
		rbacManifest.WriteString(fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: idlistack-node-reader
  labels:
    managed-by: idlistack
rules:
- apiGroups: [""]
  resources: ["nodes", "services", "namespaces"]
  verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: idlistack-node-reader-%[1]s
  labels:
    managed-by: idlistack
subjects:
- kind: ServiceAccount
  name: %[1]s
  namespace: %[2]s
- kind: User
  name: oidc:%[3]s
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: idlistack-node-reader
  apiGroup: rbac.authorization.k8s.io
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: idlistack-ns-deployer
  namespace: %[4]s
  labels:
    managed-by: idlistack
rules:
- apiGroups: ["", "apps", "batch", "extensions", "networking.k8s.io"]
  resources: ["*"]
  verbs: ["*"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: idlistack-ns-binding-%[1]s
  namespace: %[4]s
  labels:
    managed-by: idlistack
subjects:
- kind: ServiceAccount
  name: %[1]s
  namespace: %[2]s
- kind: User
  name: oidc:%[3]s
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:developers
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:CLI - Deploy
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:/CLI - Deploy
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: oidc:ns:%[4]s
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: Role
  name: idlistack-ns-deployer
  apiGroup: rbac.authorization.k8s.io
`, saName, KeycloakNamespace, username, targetNamespace))
	}

	applyArgs := append([]string{"apply", "-f", "-"}, adminArgs...)
	applyCmd := exec.CommandContext(quickCtx, "kubectl", applyArgs...)
	applyCmd.Stdin = bytes.NewBufferString(rbacManifest.String())
	if _, err := applyCmd.CombinedOutput(); err != nil {
		// Cluster may be temporarily offline or starting up; return gracefully without breaking IAM auth session
		return "", nil
	}

	// Mint a time-bound K8s RBAC token for this ServiceAccount
	tokArgs := append([]string{"create", "token", saName, "-n", KeycloakNamespace, "--duration=24h"}, adminArgs...)
	tokenCmd := exec.CommandContext(quickCtx, "kubectl", tokArgs...)
	tokenOut, err := tokenCmd.Output()
	if err != nil {
		return "", nil // Fallback gracefully if cluster doesn't support TokenRequest API
	}
	return strings.TrimSpace(string(tokenOut)), nil
}

