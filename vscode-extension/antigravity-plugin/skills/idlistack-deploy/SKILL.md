---
name: idlistack-deploy
description: >-
  Use this skill whenever the user asks to deploy, host, publish, inspect, check status,
  view logs, manage environment variables, or destroy an application with IdliStack Cloud
  (including prompts like "deploy" after building an app in Antigravity IDE).
---

# IdliStack Cloud Deployment Workflow

Helper script: `~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs`
Shared Cloud Session File: `~/.idlistack/cloud-auth.json` (synced with the IdliStack Cloud VS Code extension)
Default Cloud API: `https://16.179.218.223.sslip.io`

Follow these steps strictly in order when the user asks to deploy:

## Step 1: Check Login Status

1. Run:
   ```bash
   node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs auth-status
   ```
2. **If `authenticated` is `true`**:
   - Tell the user they are signed in as `<email>` (`<activeApps>/<maxApps>` apps) and proceed to **Step 2**.
3. **If `authenticated` is `false`**:
   - If the interactive `ask_question` tool is available, show a clickable widget asking:
     > **"You are not logged in to IdliStack Cloud yet. How would you like to authenticate?"**
     With clickable options:
     1. `(Recommended) Sign In with Email & Password`
     2. `Create New IdliStack Cloud Account`
     3. `Paste a Cloud API Token`
     4. `I will sign in via the IdliStack Cloud Sidebar Widget / Status Bar`
   - Otherwise ask the same options in plain text.
   - Then ask for:
     - **Email (User ID)** and **Password** (plus optional **Full Name** if creating a new account) — OR a pasted Cloud API token if they prefer not to share a password in chat (or tell them to re-run once they sign in via the **IdliStack Cloud** sidebar widget).
   - Authenticate via the helper script (which saves the token to `~/.idlistack/cloud-auth.json` with `0600` permissions so both the skill and the IDE sidebar/extension share it):
     - Existing account:
       ```bash
       node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs login --email "<email>" --password "<password>"
       ```
     - New account:
       ```bash
       node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs register --email "<email>" --password "<password>" --name "<fullName>"
       ```
     - Token pasted:
       ```bash
       node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs save-token --token "<token>"
       ```
   - Never print the password or raw token in your reply.

## Step 2: Inspect Workspace & Ask Confirmation

1. Inspect the active project directory:
   ```bash
   node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs inspect "<workspaceDir>"
   ```
2. Present a concise summary to the user:
   - App name (default: sanitized folder name)
   - Detected stack & runtime
   - Resource tier (`micro`, `standard`, or `heavy`), CPU/memory, replicas, and port
3. **Mandatory interactive `"Yes, Deploy"` confirmation widget:**
   - **If `ask_question` is available**, call it with a clickable widget:
     - Question: `"Ready to deploy <app-name> (<stack>, <tier> tier, port <port>) to IdliStack Cloud?"`
     - Options:
       1. `(Recommended) Yes — Deploy <app-name> now`
       2. `Change app name or port first`
       3. `Cancel deployment`
   - **Only if `ask_question` is unavailable**, ask in plain text: `"Can I deploy <app-name> to IdliStack Cloud now? (yes/no)"`.
   - Do **not** run `deploy` until the user clicks **`Yes — Deploy <app-name> now`** (or explicitly confirms `yes`). If they pick `Change app name or port first`, ask for the new name/port, inspect/confirm again, and then deploy.

## Step 3: Deploy to IdliStack Cloud

1. Once confirmed, run:
   ```bash
   node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs deploy "<workspaceDir>" "<appName>"
   ```
2. Report the outcome clearly:
   - Live Public URL (`url`)
   - Docker Hub OCI Image (`image`)
   - Isolated Namespace (`namespace`)
   - Note that the user can also use the **IdliStack Cloud** sidebar widget or status bar icon at any time to check status, view logs, or manage env vars.

## Other Cloud Management Commands

- **List deployed apps:**
  `node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs apps`
- **Check single app status:**
  `node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs status "<slug>"`
- **Fetch container logs:**
  `node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs logs "<slug>" --tail 150`
- **Manage environment variables:**
  - `env-list "<slug>"`
  - `env-set "<slug>" "<KEY>" "<VALUE>"`
  - `env-del "<slug>" "<KEY>"`
- **Destroy deployment (always ask confirmation first):**
  `node ~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/scripts/idlistack_cloud.cjs destroy "<slug>"`
