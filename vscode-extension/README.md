# IdliStack Cloud for Visual Studio Code

Zero-configuration high-availability cloud deployments directly from VS Code onto a multi-node Kubernetes (K3s) cluster — **no local Docker, `kubectl`, or `helm` required**.

## Features

- **Cross-Platform SaaS Deployments (Windows, macOS, Linux):** Open any project folder, sign in or create an account inside VS Code, and deploy in one click.
- **Zero-Config Stack & Dynamic Resource Sizing:** Supports **Node.js** (`>=20` on Debian Trixie for native addons like `sqlite3`, plus `client/` / `frontend/` monorepos), **Next.js / Vite / React**, **Python**, **Go**, **PHP**, **Ruby**, **Rust**, **Java**, **Static HTML**, and custom **`Dockerfile`** projects with automatic **`micro`**, **`standard`**, and **`heavy`** CPU/RAM/storage profiling.
- **Automatic High Availability & Multi-Worker Balancing:** Stateless deployments run **HA replicas across worker nodes** (`topologySpreadConstraints` + `podAntiAffinity`), protected by a **`PodDisruptionBudget`** (`minAvailable: 1`) and **`HorizontalPodAutoscaler`** (`2 -> 4` replicas).
- **Managed HA Databases:** Automatically detects and provisions **PostgreSQL** (`Longhorn` replicated storage) and **Redis** when required.
- **Zero-Trust Frappe + Teleport M2M Auth:** Accounts live in Frappe (`CLI-User Session`, `CLI-Namespace`, `CLI-Audit Log`), and all Kubernetes deployments run strictly via short-lived (`10m`) scoped Teleport Proxy kubeconfigs — end users never touch K3s or Teleport directly.
- **Docker Hub OCI Image Delivery:** Every build pushes its compiled OCI image via BuildKit directly to the configured Docker Hub registry tagged with `<username>-<app>-<timestamp>`.
- **Activity Bar Deploy Widget & Confirmation Controls (`v2.6.0`):** Open the **IdliStack Cloud** sidebar panel right inside VS Code or Antigravity IDE to sign in, inspect your stack/tier, confirm with **`Yes, Deploy Now`**, watch streaming build logs, open the Console Portal (`/console`), and manage live apps with one click.
- **Antigravity IDE Skill Auto-Install:** On startup, the extension automatically installs the `idlistack` Antigravity plugin (`~/.gemini/config/plugins/idlistack/`) so saying `"deploy"` in Antigravity IDE pops interactive login and **`Yes — Deploy`** widgets using the shared session.
- **Public Live URLs:** Every deployment gets an isolated namespace (`saas-<userId>-<slug>`) with dynamic quotas and an instant public URL (`http://<app>-<tenant>.16-179-218-223.sslip.io`).
- **Live Streaming Logs & Env Vars:** Watch container build/rollout logs, tail runtime logs, manage secrets (`IdliStack: Manage Environment Variables`), and tear down deployments directly inside VS Code or on the web console (`https://16.179.218.223.sslip.io/console`).

## Quick Start

1. Click **`IdliStack Cloud (Sign In)`** in the bottom status bar (or open the **IdliStack Cloud** sidebar icon).
2. Open your project folder and click **`Deploy Workspace`** -> **`Yes, Deploy Now`** (or run `IdliStack: Deploy App (Up)`).
3. Click **`Open App`** in the notification once the HA rollout completes.

## Settings

| Setting | Default | Description |
| :--- | :--- | :--- |
| `idlistack.cloudUrl` | `https://16.179.218.223.sslip.io` | SaaS Control Plane endpoint |
| `idlistack.portalUrl` | `https://16.179.218.223.sslip.io/console` | Cloud Web Console URL |

## License

MIT License
