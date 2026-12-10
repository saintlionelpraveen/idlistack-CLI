# IdliStack Cloud Deployment Rule

When the user asks to **deploy**, **host**, **publish**, **redeploy**, **inspect**, **check deployment status**, **view deployment logs**, **update cloud environment variables**, or **destroy/teardown** an application (including prompts like `"deploy"`, `"deploy my app"`, or `"push this live"` after building an application):

1. **Always** load and follow the `idlistack-deploy` skill (`~/.gemini/config/plugins/idlistack/skills/idlistack-deploy/SKILL.md`).
2. **Never** improvise custom `docker build`, `kubectl apply`, or `helm` commands to deploy the app.
3. **Never** deploy without first verifying login status and getting explicit confirmation via the interactive **`Yes — Deploy`** widget (or explicit confirmation).
4. **Never** print passwords or bearer tokens back in chat output.
