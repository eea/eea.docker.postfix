# Minimal Non-Root SMTP Smart-Host Relay

Minimal, static Go SMTP smart-host relay Docker image (`FROM scratch`) designed for hardened Kubernetes and container workloads.

- Base image: `scratch` (static binary + Mozilla CA bundle + embedded IANA tzdata, no shell, no package manager, no subprocesses)
- Non-root numeric user: `65532:65532`
- Read-only root filesystem compatible (`readOnlyRootFilesystem: true`, no writable volume required)
- Default listen port: **2525** (override with `MTP_LISTEN_PORT`; Kubernetes Services can continue exposing port `25` mapped to `targetPort: 2525`)

## Supported tags and respective Dockerfile links

> [!IMPORTANT]
> Starting with release **4.0**, the image replaces the root Rocky Linux / Postfix / supervisord stack with a single static non-root Go SMTP relay listening on port **2525** (`USER 65532:65532`). `MTP_RELAY`, `MTP_PORT`, `MTP_USER`, and `MTP_PASS` remain compatible with previous releases.

- `:latest` [*Dockerfile*](https://github.com/eea/eea.docker.postfix/blob/master/Dockerfile) - `scratch` non-root SMTP relay (port **2525**)
- `:3.5-1.2` [*Dockerfile*](https://github.com/eea/eea.docker.postfix/blob/3.5-1.2/Dockerfile) - Rocky Linux: **9** Postfix: **3.5**
- `:3.5-1.1` [*Dockerfile*](https://github.com/eea/eea.docker.postfix/blob/3.5-1.1/Dockerfile) - Rocky Linux: **9.3** Postfix: **3.5.25**
- `:3.5-1.0` [*Dockerfile*](https://github.com/eea/eea.docker.postfix/blob/3.5-1.0/Dockerfile) - Rocky Linux: **9.3** Postfix: **3.5.9**
- `:2.10-3.8` [*Dockerfile*](https://github.com/eea/eea.docker.postfix/blob/2.10-3.8/Dockerfile) - CentOS: **7** Postfix: **2.10.1**

See [older versions](https://github.com/eea/eea.docker.postfix/releases).

## Base docker image

- [hub.docker.com](https://hub.docker.com/r/eeacms/postfix)

## Source code

- [github.com](https://github.com/eea/eea.docker.postfix)

## Usage

Run the relay container hardened with a read-only root filesystem and dropped capabilities:

```bash
docker run --rm --name=postfix \
  --user 65532:65532 \
  --read-only \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  -p 2525:2525 \
  -e MTP_HOST=mail.example.org \
  -e MTP_RELAY=smtp.example.org \
  -e MTP_PORT=587 \
  -e MTP_USER=relay-user \
  -e MTP_PASS=secret \
  eeacms/postfix
```

Messages are forwarded synchronously to `MTP_RELAY:MTP_PORT` before replying `250 2.0.0 Ok` so no local mail spool is required and upstream `4xx`/`5xx` delivery errors are surfaced directly to the sender.

## Supported environment variables

### Core relay settings

- `MTP_HOST` – Hostname announced in SMTP `220`/`EHLO` greetings and sent to the upstream relay (default: container hostname).
- `MTP_BANNER` – Custom SMTP `220` greeting text (default: `<MTP_HOST> ESMTP`).
- `MTP_RELAY` – Upstream smart-host hostname or IP. When empty, the server starts with a warning and rejects incoming messages with `451`.
- `MTP_PORT` – Upstream smart-host TCP port (default: `587`).
- `MTP_USER` – Username for upstream SMTP authentication (`PLAIN` preferred, `LOGIN` fallback). Must be paired with `MTP_PASS`.
- `MTP_PASS` – Password for upstream SMTP authentication. Never written to disk or logged.
- `MTP_RELAY_DOMAINS` – Optional comma- or space-separated allowlist of recipient domains (prefix with `.` to include subdomains). When empty, all recipient domains are permitted for allowed client networks.
- `MTP_DESTINATION` – Accepted for backward compatibility (ignored; all mail is forwarded to `MTP_RELAY`).

### Listener, limits, and access control

- `MTP_LISTEN_PORT` – Container TCP listen port (default: `2525`).
- `MTP_INTERFACES` – Listen interface (`all`, `localhost`, or explicit IP; default: `all`).
- `MTP_PROTOCOLS` – IP protocol family (`all`, `ipv4`, `ipv6`, or `ipv4,ipv6`; default: `all`).
- `MTP_ALLOWED_NETWORKS` – Comma- or space-separated CIDRs permitted to connect (default: `127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7`).
- `MTP_MS_SIZE_LIMIT` – Maximum message size in bytes, advertised via `EHLO SIZE` and enforced during `MAIL` and `DATA` (default: `10485760`, 10 MiB).
- `MTP_MAX_CONNECTIONS` – Maximum concurrent client SMTP connections (default: `100`).
- `MTP_MAX_RECIPIENTS` – Maximum `RCPT TO` addresses per message (default: `100`).
- `MTP_TIMEOUT` – Read, write, and upstream dial timeout as Go duration or integer seconds (default: `30s`).
- `MTP_RETRY_ATTEMPTS` – Maximum delivery attempts on transient dial or `4xx` errors (default: `2`). Permanent `5xx` errors are not retried.
- `MTP_RETRY_DELAY` – Delay between transient retry attempts (default: `2s`).
- `MTP_LOG_FORMAT` – Structured stdout log format: `json` (default) or `text`. Logs metadata and sanitized `Subject:` header only, never message bodies or credentials.

### TLS settings

- `SMTP_TLS_SECURITY_LEVEL` – Upstream client TLS mode: `encrypt` (default when `MTP_USER`/`MTP_PASS` are set; also accepts `verify` and `secure`), `may` (default without auth), `none`, or `smtps` (implicit TLS; automatic default on port `465`). TLS 1.2+ with CA and hostname verification is enforced by default.
- `SMTP_TLS_INSECURE_SKIP_VERIFY` – Set to `true` only to skip upstream TLS certificate verification for self-signed test relays (default: `false`).
- `SMTPD_TLS_SECURITY_LEVEL` – Inbound server TLS mode: `none` (default), `may`, or `encrypt`.
- `SMTPD_TLS_CERT_FILE` / `SMTPD_TLS_KEY_FILE` – PEM certificate and private key paths required when `SMTPD_TLS_SECURITY_LEVEL` is `may` or `encrypt`.

## Copyright and license

The Initial Owner of the Original Code is European Environment Agency (EEA).
All Rights Reserved.

The Original Code is free software;
you can redistribute it and/or modify it under the terms of the GNU
General Public License as published by the Free Software Foundation;
either version 2 of the License, or (at your option) any later
version.
