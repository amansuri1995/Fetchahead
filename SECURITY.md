# Security

## Reporting a vulnerability

Please use GitHub's private vulnerability reporting (Security tab, "Report a vulnerability"). We aim to reply within three working days. Please do not open a public issue for a security problem.

## What Fetchahead does with your data

- It runs inside your network, next to your agent. There is no hosted service and no telemetry.
- Early calls use the credentials of the agent's own most recent call in that conversation. They are held in memory only, and dropped when the conversation has been idle for 10 minutes.
- The ledger and the reports contain tool names, timings and keyed hashes (HMAC-SHA256 with `FETCHAHEAD_SECRET`), never argument values or results.
- `fetchahead analyze` reads traces on your machine and writes reports there.

## Verifying a release

Each release's `checksums.txt` is signed keylessly with Sigstore, and every archive has GitHub build provenance and an SBOM.

```bash
# 1. The archive matches the signed checksum list
sha256sum --ignore-missing -c checksums.txt

# 2. The checksum list was signed by this repository's release workflow
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/amansuri1995/Fetchahead/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# 3. The archive was built by GitHub Actions from this repository
gh attestation verify fetchahead_<version>_linux_amd64.tar.gz -R amansuri1995/Fetchahead

# Container image
gh attestation verify oci://ghcr.io/amansuri1995/fetchahead:<version> -R amansuri1995/Fetchahead
```

## Supply chain

- No third-party Go dependencies: the binary is built from this repository and the Go standard library.
- GitHub Actions are pinned to commit hashes, and each job has only the permissions it needs.
- CI runs the race detector, fuzzing, govulncheck and golangci-lint on every change.
