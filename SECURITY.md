# Security policy

## Supported versions

Security fixes land on the latest release of this plugin. Older
releases do not receive backported fixes.

| Version | Supported |
|---|---|
| 1.0.x (latest release) | Yes |
| Pre-1.0.0 builds | No |

## Reporting a vulnerability

Please report security vulnerabilities **privately**:

- Preferred: GitHub Private Vulnerability Reporting on this repository
  (Security tab → "Report a vulnerability"), or
- Open a minimal placeholder issue asking for a private channel
  (no technical details in the public issue)

Please do **not** open public issues, discussions, or pull requests
describing a suspected vulnerability until it has been addressed.

## Scope

This drydock receives hypervisor/cloud credentials through the HarborMaster connection config at launch time. Never log those values, and keep credential handling inside the provider client. For the full HarborMaster security model, see
[docs/security.md](https://github.com/goharbormaster/harbormaster/blob/main/docs/security.md)
in the main repository. The organization-wide policy lives in
`goharbormaster/.github/SECURITY.md`.
