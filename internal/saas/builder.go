package saas

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/idlistack/cli/internal/buildplan"
	"github.com/idlistack/cli/internal/detect"
)

const (
	maxUploadBytes    = 55 * 1024 * 1024
	maxExtractedBytes = 250 * 1024 * 1024
	maxExtractedFiles = 10000
)

// ExtractArchiveSafe extracts a .tar.gz, .tar, or .zip archive safely into destDir.
func ExtractArchiveSafe(raw []byte, destDir string) error {
	if len(raw) == 0 {
		return fmt.Errorf("empty workspace archive")
	}
	if len(raw) > maxUploadBytes {
		return fmt.Errorf("archive exceeds 55MB limit")
	}
	cleanDest := filepath.Clean(destDir)
	if err := os.MkdirAll(cleanDest, 0755); err != nil {
		return err
	}

	// Detect zip vs gzip vs plain tar
	if len(raw) >= 4 && raw[0] == 'P' && raw[1] == 'K' {
		return extractZipSafe(raw, cleanDest)
	}
	var trReader io.Reader = bytes.NewReader(raw)
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("invalid gzip stream: %w", err)
		}
		defer gz.Close()
		trReader = gz
	}
	return extractTarSafe(trReader, cleanDest)
}

func validateRelPath(cleanDest, name string) (string, error) {
	if name == "" || name == "." {
		return "", nil
	}
	norm := filepath.ToSlash(strings.TrimPrefix(name, "./"))
	if strings.HasPrefix(norm, "/") || strings.Contains(norm, "\x00") {
		return "", fmt.Errorf("unsafe path in archive: %s", name)
	}
	target := filepath.Clean(filepath.Join(cleanDest, filepath.FromSlash(norm)))
	rel, err := filepath.Rel(cleanDest, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes workspace root: %s", name)
	}
	return target, nil
}

func extractTarSafe(r io.Reader, cleanDest string) error {
	tr := tar.NewReader(r)
	var totalBytes int64
	var fileCount int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("corrupt tar archive: %w", err)
		}
		fileCount++
		if fileCount > maxExtractedFiles {
			return fmt.Errorf("archive exceeds max file count (%d)", maxExtractedFiles)
		}
		target, err := validateRelPath(cleanDest, hdr.Name)
		if err != nil {
			return err
		}
		if target == "" || target == cleanDest {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || totalBytes+hdr.Size > maxExtractedBytes {
				return fmt.Errorf("extracted workspace exceeds 250MB limit")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0755
			if mode == 0 {
				mode = 0644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.CopyN(f, tr, hdr.Size)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			totalBytes += n
		case tar.TypeXHeader, tar.TypeXGlobalHeader:
			continue
		default:
			// Ignore symlinks/devices safely rather than allowing escape links
			continue
		}
	}
}

func extractZipSafe(raw []byte, cleanDest string) error {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return fmt.Errorf("invalid zip archive: %w", err)
	}
	if len(zr.File) > maxExtractedFiles {
		return fmt.Errorf("archive exceeds max file count (%d)", maxExtractedFiles)
	}
	var totalBytes int64
	for _, zf := range zr.File {
		target, err := validateRelPath(cleanDest, zf.Name)
		if err != nil {
			return err
		}
		if target == "" || target == cleanDest {
			continue
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			rc.Close()
			return err
		}
		limited := io.LimitReader(rc, maxExtractedBytes-totalBytes+1)
		n, copyErr := io.Copy(f, limited)
		f.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		totalBytes += n
		if totalBytes > maxExtractedBytes {
			return fmt.Errorf("extracted workspace exceeds 250MB limit")
		}
	}
	return nil
}

// DetectAndPrepareDockerfile resolves either user Dockerfile or generated Dockerfile from Railpack/IdliStack detection.
func DetectAndPrepareDockerfile(ctx context.Context, projectDir string, portOverride int) (*buildplan.Plan, string, bool, error) {
	// Check existing Dockerfile first
	for _, candidate := range []string{"Dockerfile", "dockerfile"} {
		dfPath := filepath.Join(projectDir, candidate)
		if data, err := os.ReadFile(dfPath); err == nil {
			port := parseDockerfilePort(string(data))
			if portOverride > 0 {
				port = portOverride
			}
			if port == 0 {
				port = 3000
			}
			plan := &buildplan.Plan{
				PlanVersion:         "1",
				Provider:            "docker",
				Stack:               "Dockerfile",
				Port:                port,
				DockerfilePath:      candidate,
				StartCmd:            "(defined in Dockerfile)",
				DetectionConfidence: "high",
				DetectionSource:     "dockerfile",
			}
			detect.ApplyDynamicResources(projectDir, plan)
			return plan, dfPath, false, nil
		}
	}

	plan, err := detect.Detect(ctx, projectDir, nil, false)
	if err != nil && plan == nil {
		return nil, "", false, fmt.Errorf("failed to detect application stack: %w", err)
	}
	if plan == nil {
		return nil, "", false, fmt.Errorf("could not detect a supported stack or Dockerfile")
	}
	plan.Normalize()
	if plan.DockerfilePath != "" {
		cand := filepath.Clean(filepath.FromSlash(strings.TrimSpace(plan.DockerfilePath)))
		if cand != "." && cand != ".." && !filepath.IsAbs(cand) && !strings.HasPrefix(cand, ".."+string(filepath.Separator)) {
			fullDF := filepath.Join(projectDir, cand)
			if data, rErr := os.ReadFile(fullDF); rErr == nil {
				if portOverride > 0 {
					plan.Port = portOverride
				} else if plan.Port <= 0 {
					if parsed := parseDockerfilePort(string(data)); parsed > 0 {
						plan.Port = parsed
					} else {
						plan.Port = 3000
					}
				}
				detect.ApplyDynamicResources(projectDir, plan)
				return plan, fullDF, false, nil
			}
		}
	}
	if portOverride > 0 {
		plan.Port = portOverride
	}

	if plan.Provider == "go" && isNonServerGoCLI(projectDir) {
		return nil, "", false, fmt.Errorf("detected a Go CLI tool (entrypoint executes CLI commands with no HTTP/TCP server listener), not a web application; open a web app folder or add a Dockerfile specifying the server command")
	}

	dfContent, resolvedPort := generateDockerfileFromPlan(projectDir, plan)
	plan.Port = resolvedPort
	if portOverride > 0 {
		plan.Port = portOverride
	}
	if plan.Port <= 0 {
		plan.Port = 3000
	}
	detect.ApplyDynamicResources(projectDir, plan)

	genPath := filepath.Join(projectDir, ".Dockerfile.idlistack")
	if err := os.WriteFile(genPath, []byte(dfContent), 0644); err != nil {
		return nil, "", false, fmt.Errorf("write generated Dockerfile: %w", err)
	}
	return plan, genPath, true, nil
}

var exposeRe = regexp.MustCompile(`(?im)^\s*EXPOSE\s+(\d+)`)

func parseDockerfilePort(content string) int {
	m := exposeRe.FindStringSubmatch(content)
	if len(m) >= 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 && p < 65536 {
			return p
		}
	}
	return 0
}

func isNonServerGoCLI(projectDir string) bool {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return false
	}
	hasRootGo := false
	hasServer := false
	hasDirectCLI := false
	hasCmdExecute := false
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(projectDir, ent.Name()))
		if err != nil {
			continue
		}
		src := string(raw)
		hasRootGo = true
		for _, tok := range []string{"net/http", "ListenAndServe", "http.Serve(", "net.Listen(", "gin.", "echo.", "fiber.", "chi."} {
			if strings.Contains(src, tok) {
				hasServer = true
			}
		}
		for _, tok := range []string{"github.com/spf13/cobra", "github.com/urfave/cli", "cli.NewApp("} {
			if strings.Contains(src, tok) {
				hasDirectCLI = true
			}
		}
		if strings.Contains(src, "cmd.Execute(") {
			hasCmdExecute = true
		}
	}
	if !hasRootGo || hasServer {
		return false
	}
	if hasDirectCLI {
		return true
	}
	if hasCmdExecute {
		if cmdEntries, err := os.ReadDir(filepath.Join(projectDir, "cmd")); err == nil {
			for _, ent := range cmdEntries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
					continue
				}
				if raw, err := os.ReadFile(filepath.Join(projectDir, "cmd", ent.Name())); err == nil && strings.Contains(string(raw), "github.com/spf13/cobra") {
					return true
				}
			}
		}
	}
	return false
}

func normalizeMajorMinor(runtime, def string, majorOnly bool) string {
	r := strings.TrimSpace(runtime)
	if r == "" || r == "latest" || r == "lts" {
		return def
	}
	parts := strings.Split(strings.TrimPrefix(r, "v"), ".")
	if majorOnly || len(parts) < 2 {
		if parts[0] != "" {
			return parts[0]
		}
		return def
	}
	return parts[0] + "." + parts[1]
}

func resolveNodeBaseImage(runtime string) string {
	majorStr := normalizeMajorMinor(runtime, "22", true)
	if major, err := strconv.Atoi(majorStr); err == nil && major > 0 && major < 20 {
		return "node:" + majorStr + "-bookworm-slim"
	}
	return "node:" + majorStr + "-trixie-slim"
}

func resolveBaseImage(plan *buildplan.Plan) string {
	switch plan.Provider {
	case "node":
		return resolveNodeBaseImage(plan.Runtime)
	case "python":
		return "python:" + normalizeMajorMinor(plan.Runtime, "3.12", false) + "-slim"
	case "go":
		return "golang:" + normalizeMajorMinor(plan.Runtime, "1.24", false) + "-alpine"
	case "rust":
		return "rust:1-bookworm"
	case "ruby":
		return "ruby:" + normalizeMajorMinor(plan.Runtime, "3.3", false) + "-slim"
	case "php":
		return "php:" + normalizeMajorMinor(plan.Runtime, "8.2", false) + "-apache"
	case "java":
		return "eclipse-temurin:21-jdk-alpine"
	case "bun":
		return "oven/bun:latest"
	case "deno":
		return "denoland/deno:latest"
	case "static", "staticfile":
		return "nginx:alpine"
	default:
		return resolveNodeBaseImage("")
	}
}

func hasAnyFile(dir string, names ...string) bool {
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			return true
		}
	}
	return false
}

func isStaticCaddyPlan(projectDir string, plan *buildplan.Plan) bool {
	if plan.Provider == "static" || plan.Provider == "staticfile" || plan.DetectedFramework == "staticfile" {
		return true
	}
	if strings.Contains(plan.StartCmd, "Caddyfile") || strings.Contains(plan.BuildCmd, "Caddyfile") {
		if !hasAnyFile(projectDir, "composer.json", "index.php") {
			return true
		}
	}
	return false
}

func nodeInstallCmd(dir string) string {
	switch {
	case hasAnyFile(dir, "pnpm-lock.yaml"):
		return "corepack enable && pnpm install"
	case hasAnyFile(dir, "yarn.lock"):
		return "corepack enable && yarn install"
	case hasAnyFile(dir, "package-lock.json"):
		return "npm ci --include=dev || npm install --include=dev"
	case hasAnyFile(dir, "package.json"):
		return "npm install --include=dev"
	default:
		return ""
	}
}

func hasNodeWorkspaces(projectDir string) bool {
	if hasAnyFile(projectDir, "pnpm-workspace.yaml") {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(projectDir, "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return false
	}
	return len(bytes.TrimSpace(pkg.Workspaces)) > 0 && string(bytes.TrimSpace(pkg.Workspaces)) != "null"
}

func findNodeSubpackages(projectDir string) []string {
	if hasNodeWorkspaces(projectDir) {
		return nil
	}
	var dirs []string
	skipDirs := map[string]bool{
		"node_modules": true, ".git": true, "dist": true, "build": true,
		".next": true, "out": true, "coverage": true, "vendor": true,
	}
	_ = filepath.WalkDir(projectDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, rErr := filepath.Rel(projectDir, path)
		if rErr != nil || rel == "." {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || skipDirs[name] {
			return filepath.SkipDir
		}
		slashRel := filepath.ToSlash(rel)
		if strings.ContainsAny(slashRel, "\"'`$;|&<>\\\n\r") {
			return filepath.SkipDir
		}
		// Inspect up to depth 2 (e.g. client/, packages/web/)
		if strings.Count(slashRel, "/") >= 2 {
			return filepath.SkipDir
		}
		if hasAnyFile(path, "package.json") {
			dirs = append(dirs, slashRel)
		}
		return nil
	})
	sort.Strings(dirs)
	return dirs
}

func appendNodeInstallSteps(df *strings.Builder, projectDir string) {
	if cmd := nodeInstallCmd(projectDir); cmd != "" {
		df.WriteString(fmt.Sprintf("RUN %s\n", cmd))
	}
	for _, sub := range findNodeSubpackages(projectDir) {
		if cmd := nodeInstallCmd(filepath.Join(projectDir, filepath.FromSlash(sub))); cmd != "" {
			df.WriteString(fmt.Sprintf("RUN cd %q && (%s)\n", sub, cmd))
		}
	}
}

func isSyntheticEnvKey(k, v string) bool {
	if strings.Contains(v, "{{") || v == "<nil>" {
		return true
	}
	ku := strings.ToUpper(strings.TrimSpace(k))
	for _, prefix := range []string{"MISE_", "RAILPACK_", "CADDY_", "FRANKENPHP_"} {
		if strings.HasPrefix(ku, prefix) {
			return true
		}
	}
	switch ku {
	case "OCTANE_SERVER", "SERVER_NAME", "PHP_INI_DIR", "COMPOSER_CACHE_DIR":
		return true
	}
	return false
}

func isSyntheticStartCmd(provider, startCmd string) bool {
	s := strings.TrimSpace(startCmd)
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		return true
	}
	sl := strings.ToLower(s)
	if strings.Contains(sl, "/start-container.sh") ||
		strings.Contains(sl, "start-container.sh") ||
		strings.Contains(sl, "/caddyfile") ||
		strings.Contains(sl, "caddy run") {
		return true
	}
	if provider == "php" && strings.Contains(sl, "frankenphp") {
		return true
	}
	return false
}

func appendEnvExposeCmd(df *strings.Builder, plan *buildplan.Plan, port int) {
	envKeys := make([]string, 0, len(plan.Env))
	for k, v := range plan.Env {
		if !isSyntheticEnvKey(k, v) {
			envKeys = append(envKeys, k)
		}
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		df.WriteString(fmt.Sprintf("ENV %s=%q\n", k, plan.Env[k]))
	}
	df.WriteString(fmt.Sprintf("EXPOSE %d\n", port))

	startCmd := strings.TrimSpace(plan.StartCmd)
	if !isSyntheticStartCmd(plan.Provider, startCmd) {
		if strings.ContainsAny(startCmd, "&|;><$") || strings.Contains(startCmd, "cd ") {
			b, _ := json.Marshal([]string{"sh", "-c", startCmd})
			df.WriteString(fmt.Sprintf("CMD %s\n", string(b)))
		} else {
			b, _ := json.Marshal(strings.Fields(startCmd))
			df.WriteString(fmt.Sprintf("CMD %s\n", string(b)))
		}
	}
}

func sanitizeComposeDest(dest string) (string, bool) {
	d := filepath.ToSlash(filepath.Clean(strings.TrimSpace(dest)))
	if !strings.HasPrefix(d, "/") || d == "/" || strings.ContainsAny(d, "\"'`\n\r") {
		return "", false
	}
	switch d {
	case "/bin", "/sbin", "/usr", "/lib", "/lib64", "/etc", "/proc", "/sys", "/dev":
		return "", false
	}
	return d, true
}

func sanitizeComposeBindSrc(src string) (string, bool) {
	s := strings.TrimSpace(src)
	if s == "" || filepath.IsAbs(s) || strings.HasPrefix(s, "/") || strings.ContainsAny(s, "\"'`\n\r") {
		return "", false
	}
	if !strings.HasPrefix(s, "./") && !strings.Contains(s, "/") {
		return "", false
	}
	rel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(s)))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

func appendComposeDockerfile(projectDir string, plan *buildplan.Plan, port int) (string, int) {
	if port <= 0 {
		port = 80
	}
	base := strings.TrimSpace(plan.ComposeImage)
	if base == "" {
		base = resolveBaseImage(plan)
	}

	type volMount struct {
		rel    string
		dest   string
		hasSrc bool
		isFile bool
	}
	var dirMounts []volMount
	var fileCopies []volMount
	seenDest := make(map[string]bool)

	for _, rawVol := range plan.ComposeVolumes {
		parts := strings.Split(strings.TrimSpace(rawVol), ":")
		var src, rawDest string
		if len(parts) == 1 {
			rawDest = parts[0]
		} else {
			src = parts[0]
			rawDest = parts[1]
		}
		dest, ok := sanitizeComposeDest(rawDest)
		if !ok || seenDest[dest] {
			continue
		}
		seenDest[dest] = true

		if rel, ok := sanitizeComposeBindSrc(src); ok {
			if info, err := os.Stat(filepath.Join(projectDir, filepath.FromSlash(rel))); err == nil {
				if !info.IsDir() {
					fileCopies = append(fileCopies, volMount{rel: rel, dest: dest, hasSrc: true, isFile: true})
					continue
				}
				dirMounts = append(dirMounts, volMount{rel: rel, dest: dest, hasSrc: true})
				continue
			}
		}
		dirMounts = append(dirMounts, volMount{dest: dest})
	}

	var df strings.Builder
	if len(dirMounts) > 0 {
		df.WriteString("FROM alpine:3.20 AS compose_vols\n")
		for i, vm := range dirMounts {
			stageDir := fmt.Sprintf("/compose_vols/%d", i)
			if vm.hasSrc {
				copyArgs, _ := json.Marshal([]string{vm.rel, stageDir + "/"})
				df.WriteString(fmt.Sprintf("COPY %s\n", string(copyArgs)))
			}
			df.WriteString(fmt.Sprintf("RUN mkdir -p %s && chmod -R 0777 %s\n", stageDir, stageDir))
		}
		df.WriteString("\n")
	}

	df.WriteString(fmt.Sprintf("FROM %s\n", base))
	for i, vm := range dirMounts {
		copyArgs, _ := json.Marshal([]string{fmt.Sprintf("/compose_vols/%d", i), vm.dest})
		df.WriteString(fmt.Sprintf("COPY --from=compose_vols --chmod=0777 %s\n", string(copyArgs)))
	}
	for _, fc := range fileCopies {
		copyArgs, _ := json.Marshal([]string{fc.rel, fc.dest})
		df.WriteString(fmt.Sprintf("COPY --chmod=0644 %s\n", string(copyArgs)))
	}
	appendEnvExposeCmd(&df, plan, port)
	return df.String(), port
}

func appendPhpDockerfile(projectDir string, plan *buildplan.Plan, port int) (string, int) {
	if port <= 0 {
		port = 80
	}
	base := resolveBaseImage(plan)
	hasComposer := hasAnyFile(projectDir, "composer.json") || strings.Contains(strings.ToLower(plan.InstallCmd), "composer")
	isLaravelDocRoot := !hasAnyFile(projectDir, "index.php") && hasAnyFile(projectDir, "public/index.php")

	var df strings.Builder
	df.WriteString(fmt.Sprintf("FROM %s AS phpbase\n", base))
	df.WriteString("RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \\\n")
	df.WriteString("    libpng-dev libjpeg62-turbo-dev libfreetype6-dev libzip-dev libpq-dev libicu-dev unzip git && \\\n")
	df.WriteString("  docker-php-ext-configure gd --with-freetype --with-jpeg && \\\n")
	df.WriteString("  docker-php-ext-install -j\"$(nproc)\" mysqli pdo pdo_mysql pdo_pgsql gd zip intl bcmath opcache && \\\n")
	df.WriteString("  a2enmod rewrite expires deflate headers && \\\n")
	df.WriteString("  printf 'ServerName localhost\\n<Directory /var/www/html>\\n  AllowOverride All\\n</Directory>\\nSetEnvIf X-Forwarded-Proto \"https\" HTTPS=on\\n' > /etc/apache2/conf-available/idlistack.conf && \\\n")
	df.WriteString("  a2enconf idlistack && \\\n")
	if isLaravelDocRoot {
		df.WriteString("  sed -ri -e 's!/var/www/html!/var/www/html/public!g' /etc/apache2/sites-available/*.conf /etc/apache2/apache2.conf && \\\n")
	}
	df.WriteString("  rm -rf /var/lib/apt/lists/*\n\n")

	df.WriteString("FROM phpbase AS builder\nWORKDIR /var/www/html\n")
	if hasComposer {
		df.WriteString("COPY --from=composer:2 /usr/bin/composer /usr/bin/composer\n")
	}
	df.WriteString("COPY . .\n")
	if hasComposer {
		df.WriteString("RUN if [ -f composer.json ]; then composer install --no-dev --optimize-autoloader --no-interaction; fi\n")
	}
	if plan.BuildCmd != "" && !strings.Contains(strings.ToLower(plan.BuildCmd), "railpack") && !strings.Contains(strings.ToLower(plan.BuildCmd), "caddyfile") {
		df.WriteString(fmt.Sprintf("RUN %s\n", plan.BuildCmd))
	}

	df.WriteString("\nFROM phpbase\nWORKDIR /var/www/html\n")
	df.WriteString("COPY --from=builder /var/www/html /var/www/html\n")
	df.WriteString("RUN rm -f /var/www/html/.Dockerfile.idlistack && chown -R www-data:www-data /var/www/html\n")
	appendEnvExposeCmd(&df, plan, port)
	return df.String(), port
}

func generateDockerfileFromPlan(projectDir string, plan *buildplan.Plan) (string, int) {
	port := plan.Port
	if plan.Provider == "compose" || strings.TrimSpace(plan.ComposeImage) != "" {
		return appendComposeDockerfile(projectDir, plan, port)
	}
	if isStaticCaddyPlan(projectDir, plan) {
		if hasAnyFile(projectDir, "package.json") {
			// Node-built SPA (e.g. Vite / React / Vue / Astro) -> static Nginx
			var df strings.Builder
			df.WriteString(fmt.Sprintf("FROM %s AS builder\nWORKDIR /app\nCOPY . .\n", resolveNodeBaseImage(plan.Runtime)))
			appendNodeInstallSteps(&df, projectDir)
			if hasAnyFile(projectDir, "pnpm-lock.yaml") {
				df.WriteString("RUN pnpm run build\n")
			} else if hasAnyFile(projectDir, "yarn.lock") {
				df.WriteString("RUN yarn build\n")
			} else {
				df.WriteString("RUN npm run build\n")
			}
			df.WriteString("FROM nginx:alpine\n")
			df.WriteString("RUN rm -rf /usr/share/nginx/html/*\n")
			df.WriteString("COPY --from=builder /app/ /tmp/app_out/\n")
			df.WriteString("RUN if [ -d /tmp/app_out/dist ]; then cp -r /tmp/app_out/dist/* /usr/share/nginx/html/; elif [ -d /tmp/app_out/build ]; then cp -r /tmp/app_out/build/* /usr/share/nginx/html/; elif [ -d /tmp/app_out/out ]; then cp -r /tmp/app_out/out/* /usr/share/nginx/html/; else cp -r /tmp/app_out/* /usr/share/nginx/html/; fi && rm -rf /tmp/app_out\n")
			df.WriteString("EXPOSE 80\n")
			return df.String(), 80
		}
		staticSrc := "."
		if plan.StaticDir != "" {
			staticSrc = plan.StaticDir
		}
		df := fmt.Sprintf("FROM nginx:alpine\nCOPY %s /usr/share/nginx/html\nEXPOSE 80\n", staticSrc)
		return df, 80
	}

	if plan.Provider == "php" {
		return appendPhpDockerfile(projectDir, plan, port)
	}

	if plan.Provider == "go" {
		if port == 0 {
			port = 8080
		}
		base := resolveBaseImage(plan)
		var df strings.Builder
		df.WriteString(fmt.Sprintf("FROM %s AS builder\nWORKDIR /src\nCOPY . .\n", base))
		df.WriteString("RUN if [ -f go.mod ]; then go mod download; fi\n")
		df.WriteString("RUN CGO_ENABLED=0 go build -o /out/server .\n")
		df.WriteString("FROM alpine:3.20\nRUN apk add --no-cache ca-certificates\nWORKDIR /app\n")
		df.WriteString("COPY --from=builder /out/server /app/server\n")
		df.WriteString(fmt.Sprintf("EXPOSE %d\nCMD [\"/app/server\"]\n", port))
		return df.String(), port
	}

	if port == 0 {
		switch plan.Provider {
		case "python":
			port = 8000
		default:
			port = 3000
		}
	}

	base := resolveBaseImage(plan)
	workdir := "/app"

	var df strings.Builder
	df.WriteString(fmt.Sprintf("FROM %s AS builder\nWORKDIR %s\nCOPY . .\n", base, workdir))
	if plan.PreInstallCmd != "" {
		df.WriteString(fmt.Sprintf("RUN %s\n", plan.PreInstallCmd))
	}
	switch plan.Provider {
	case "node":
		appendNodeInstallSteps(&df, projectDir)
	case "python":
		if plan.InstallCmd != "" {
			df.WriteString(fmt.Sprintf("RUN %s\n", plan.InstallCmd))
		} else if _, err := os.Stat(filepath.Join(projectDir, "requirements.txt")); err == nil {
			df.WriteString("RUN pip install --no-cache-dir -r requirements.txt\n")
		}
	default:
		if plan.InstallCmd != "" {
			df.WriteString(fmt.Sprintf("RUN %s\n", plan.InstallCmd))
		}
	}
	if plan.BuildCmd != "" {
		df.WriteString(fmt.Sprintf("RUN %s\n", plan.BuildCmd))
	}

	df.WriteString(fmt.Sprintf("\nFROM %s\nWORKDIR %s\n", base, workdir))
	if plan.Provider == "python" {
		df.WriteString("COPY --from=builder /usr/local /usr/local\n")
	}
	df.WriteString(fmt.Sprintf("COPY --from=builder %s %s\n", workdir, workdir))
	appendEnvExposeCmd(&df, plan, port)
	return df.String(), port
}

// RegistryAuth holds optional username/password credentials for pushing/pulling OCI images.
type RegistryAuth struct {
	Username string
	Password string
}

// NormalizeRegistry splits a configured registry value into (registryHost, repoPath).
// Examples:
//   - "10.20.20.197:30500"      -> ("10.20.20.197:30500", "")
//   - "docker.io/messitebi/cli" -> ("docker.io", "messitebi/cli")
//   - "messitebi/cli"           -> ("docker.io", "messitebi/cli")
//   - "docker.io/messitebi"     -> ("docker.io", "messitebi")
func NormalizeRegistry(raw string) (string, string) {
	clean := strings.Trim(strings.TrimSpace(raw), "/")
	if clean == "" {
		return "", ""
	}
	parts := strings.Split(clean, "/")
	first := parts[0]
	hasDomainOrPort := strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")
	if !hasDomainOrPort {
		return "docker.io", clean
	}
	if len(parts) == 1 {
		return first, ""
	}
	return first, strings.Join(parts[1:], "/")
}

// RegistryHostFromRef extracts the registry host portion of a full image reference.
func RegistryHostFromRef(imageRef string) string {
	ref := strings.TrimSpace(imageRef)
	if ref == "" {
		return ""
	}
	first, _, hasSlash := strings.Cut(ref, "/")
	if !hasSlash {
		return "docker.io"
	}
	if strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost") {
		return first
	}
	return "docker.io"
}

// IsInsecureRegistryHost reports whether host is a local/IP/HTTP registry that needs registry.insecure=true.
func IsInsecureRegistryHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".svc.cluster.local") {
		return true
	}
	return net.ParseIP(h) != nil
}

// IsInsecureRegistryImageRef reports whether imageRef targets an insecure/plain-HTTP registry.
func IsInsecureRegistryImageRef(imageRef string) bool {
	return IsInsecureRegistryHost(RegistryHostFromRef(imageRef))
}

var nonTagCharRe = regexp.MustCompile(`[^a-z0-9._-]+`)

// SanitizeImageTag normalizes a string into a valid OCI image tag (<=128 chars).
func SanitizeImageTag(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonTagCharRe.ReplaceAllString(s, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, ".-_")
	if s == "" {
		s = "latest"
	}
	if len(s) > 128 {
		s = strings.TrimRight(s[:128], ".-_")
		if s == "" {
			s = "latest"
		}
	}
	return s
}

// SanitizeRegistryUser derives a clean DNS/tag-safe username label from a User record.
func SanitizeRegistryUser(u *User) string {
	if u == nil {
		return "user"
	}
	raw := strings.TrimSpace(u.Email)
	if local, _, ok := strings.Cut(raw, "@"); ok && local != "" {
		raw = local
	}
	if raw == "" {
		raw = u.ID
	}
	s := strings.ToLower(raw)
	s = strings.ReplaceAll(s, "_", "-")
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	if s == "" {
		s = SanitizeSlug(u.ID)
	}
	if s == "" {
		return "user"
	}
	return s
}

// BuildImageRef formats the destination OCI image reference for a deployment.
// When registry points to a single shared repo (e.g. "docker.io/messitebi/cli"),
// it pushes there with tag "<username>-<slug>-<timestamp>".
func BuildImageRef(registry string, u *User, slug, timestamp string) string {
	host, repoPath := NormalizeRegistry(registry)
	appSlug := SanitizeSlug(slug)
	userLabel := SanitizeRegistryUser(u)
	ts := SanitizeImageTag(timestamp)

	if host == "" {
		return fmt.Sprintf("saas-%s-%s:%s", userLabel, appSlug, ts)
	}
	if repoPath == "" {
		uid := userLabel
		if u != nil && strings.TrimSpace(u.ID) != "" {
			uid = strings.TrimSpace(u.ID)
		}
		return fmt.Sprintf("%s/saas-%s-%s:%s", host, uid, appSlug, ts)
	}
	if strings.Contains(repoPath, "/") {
		tag := SanitizeImageTag(fmt.Sprintf("%s-%s-%s", userLabel, appSlug, ts))
		return fmt.Sprintf("%s/%s:%s", host, repoPath, tag)
	}
	return fmt.Sprintf("%s/%s/%s-%s:%s", host, repoPath, userLabel, appSlug, ts)
}

// BuildDockerConfigJSON generates a Docker config.json payload for authenticating buildctl or K8s pulls.
func BuildDockerConfigJSON(registryHost, username, password string) ([]byte, error) {
	user := strings.TrimSpace(username)
	pass := strings.TrimSpace(password)
	if user == "" || pass == "" {
		return nil, fmt.Errorf("registry username and password/token are required")
	}
	host, _ := NormalizeRegistry(registryHost)
	authKey := host
	switch strings.ToLower(host) {
	case "", "docker.io", "index.docker.io", "registry-1.docker.io":
		authKey = "https://index.docker.io/v1/"
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	payload := map[string]interface{}{
		"auths": map[string]interface{}{
			authKey: map[string]string{
				"username": user,
				"password": pass,
				"auth":     encoded,
			},
		},
	}
	return json.Marshal(payload)
}

// BuildAndPushImage builds with remote/in-cluster BuildKit via buildctl and pushes directly to the configured registry.
func BuildAndPushImage(ctx context.Context, buildkitAddr, projectDir, dockerfilePath, imageRef string, logFn func(string)) error {
	return BuildAndPushImageWithAuth(ctx, buildkitAddr, projectDir, dockerfilePath, imageRef, RegistryAuth{}, logFn)
}

// BuildAndPushImageWithAuth builds with BuildKit via buildctl and pushes with optional registry credentials.
func BuildAndPushImageWithAuth(ctx context.Context, buildkitAddr, projectDir, dockerfilePath, imageRef string, auth RegistryAuth, logFn func(string)) error {
	outputOpt := fmt.Sprintf("type=image,name=%s,push=true", imageRef)
	if IsInsecureRegistryImageRef(imageRef) {
		outputOpt += ",registry.insecure=true"
	}

	args := []string{
		"--addr", buildkitAddr,
		"build",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + projectDir,
		"--local", "dockerfile=" + filepath.Dir(dockerfilePath),
		"--opt", "filename=" + filepath.Base(dockerfilePath),
		"--output", outputOpt,
		"--progress=plain",
	}

	cmd := exec.CommandContext(ctx, "buildctl", args...)
	if strings.TrimSpace(auth.Username) != "" && strings.TrimSpace(auth.Password) != "" {
		cfgJSON, err := BuildDockerConfigJSON(RegistryHostFromRef(imageRef), auth.Username, auth.Password)
		if err != nil {
			return err
		}
		cfgDir, err := os.MkdirTemp("", "idli-docker-cfg-*")
		if err != nil {
			return fmt.Errorf("create temp docker config dir: %w", err)
		}
		defer os.RemoveAll(cfgDir)
		_ = os.Chmod(cfgDir, 0700)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgJSON, 0600); err != nil {
			return fmt.Errorf("write temp docker config.json: %w", err)
		}
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "DOCKER_CONFIG=") {
				env = append(env, kv)
			}
		}
		cmd.Env = append(env, "DOCKER_CONFIG="+cfgDir)
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return fmt.Errorf("start buildctl: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		pw.Close()
		done <- err
	}()

	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		if logFn != nil {
			logFn(scanner.Text())
		}
	}
	pr.Close()

	if err := <-done; err != nil {
		return fmt.Errorf("buildctl failed: %w", err)
	}
	return nil
}
