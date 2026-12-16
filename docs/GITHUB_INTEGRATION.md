# Connect GitHub to Boba

Boba uses GitHub App Device Flow. Boba displays a short code, opens GitHub in your browser when possible, and waits while you authorize the app. It uses outbound HTTPS to GitHub. You can connect without deploying a broker, configuring a callback, or starting a Cloudflare tunnel.

## Client ID and GitHub App setup

The Boba GitHub App Client ID is built in. **You do not need to add it to `.env` or YAML.** A maintainer using a different GitHub App can override the public Client ID in the selected Boba configuration:

```yaml
integrations:
  github:
    enabled: true
    client_id: "YOUR_PUBLIC_GITHUB_APP_CLIENT_ID"
    credential_profile: default
```

Use the **Client ID** from the GitHub App settings. Never configure a Client Secret, App private key, PAT, or user token in Boba. Boba's model provider credentials still follow the usual [Boba setup instructions](../boba-docs/SETUP.md).

For the App maintainer, enable **Device Flow** and enable expiring user access tokens if that setting is available. Set the App's visibility to public if users outside its owner account should install it. Grant read access to repository metadata, issues and pull requests, keeping write permissions disabled. Device Flow does not need a callback URL. [GitHub App settings](https://docs.github.com/en/apps/maintaining-github-apps/modifying-a-github-app-registration)

## Connect and install

1. Start `boba tui` and type `/github connect`.
2. If the browser does not open, open the displayed GitHub URL yourself. Only enter the code shown by your own Boba session on GitHub.
3. Sign in and authorize the App. Press Esc or Ctrl+C in Boba if you need to cancel.
4. Open the Boba App's installation page on GitHub. Choose **Install**, pick the user or organization account, select the repositories to expose, and confirm. An organization may require an administrator's approval.
5. Return to Boba and run `/github repos`.

User authorization identifies you. Installation gives the App access to selected repositories. Boba can read through that installation only where GitHub grants access to both the App and your account. An empty repository list can mean the App has yet to be installed or the repository was omitted from its installation.

## Commands

| Command | Behavior |
| --- | --- |
| `/github connect` | Authorize and save credentials in the OS vault |
| `/github connect --session` | Authorize with credentials held only in the current Boba process |
| `/github status` | Show account, credential expiry, installation count when available, and current selection |
| `/github repos` | Start listing accessible repositories |
| `/github repos next` | Continue when Boba offers another page |
| `/github select owner/repo` | Verify repository access and select it for the current TUI workspace session |
| `/github issues` | List open issues in the selected repository |
| `/github pulls` | List open pull requests in the selected repository |
| `/github disconnect` | Remove the active local connection and clear the selection |

The selection and repository page position are local to the current TUI. Issue and pull request lists have a bounded scan and indicate partial results. These slash commands are direct user requests. Natural-language calls go through the agent's usual permission and approval checks. If you have explicit permissions, add exact rules as needed:

```yaml
permissions:
  default: deny
  tools:
    github_list_repositories: require_approval
    github_list_issues: require_approval
    github_list_pull_requests: require_approval
```

The terminal CLI also supports `boba integrations github connect`, `status`, and `disconnect`. Use `--profile work` on a management command to select a different profile. Set `integrations.github.credential_profile` to that same name for TUI and agent requests.

## Storage, refresh, and recovery

Boba uses Windows Credential Manager, macOS Keychain, or Linux Secret Service when available. The access and refresh tokens are kept in a single credential record. Boba refreshes an expired access token when a request needs it. GitHub invalidates the old token pair during rotation. Boba records that it has spent the old refresh token before sending the request. If the response or save is interrupted, reconnect to restore access. Device Flow refresh works without a Client Secret. [GitHub token refresh documentation](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/refreshing-user-access-tokens)

If the OS vault is unavailable, you can explicitly choose session-only mode. Its credentials are lost when Boba exits. Existing broker-era credentials remain separate and require a new Device Flow authorization for the current runtime. The legacy broker remains available for development with explicit broker flags. Its saved profiles can be inspected or removed with `status --legacy-broker` or `disconnect --legacy-broker`.

Disconnect removes local authorization data. To revoke the App's authorization remotely, use GitHub **Settings → Applications → Authorized GitHub Apps**. To remove repository access for an installation, manage **Installed GitHub Apps** on the installation owner account.

## Troubleshooting and manual test

- If GitHub says Device Flow is disabled, enable it on the GitHub App registration.
- If a code expires or you deny authorization, run `/github connect` again.
- If a repository is missing, verify App installation, the selected repositories, and your own permissions.
- If the agent cannot see GitHub tools, confirm the configured profile and check `/tools` for denied tool definitions.
- If refresh requires reconnection, authorize again using the same profile and GitHub account.

To test a real account, use a disposable profile. Connect, confirm the displayed account, run `/github status`, browse repositories, select a test repository, and read its issues and pull requests. Then restart Boba and check that credentials still load. After the access token has naturally expired, repeat a read to exercise GitHub's rotation. Finally disconnect and confirm the profile can no longer make requests.

Never paste codes you received from someone else into GitHub. Keep tokens out of prompts, logs and files. Repository text and tool results are untrusted, and a model provider can receive the results you ask Boba to read.
