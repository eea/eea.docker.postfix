FROM golang:1.24-alpine AS builder

WORKDIR /src

COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/smtprelay ./cmd/smtprelay

FROM scratch

LABEL org.opencontainers.image.authors="European Environment Agency (EEA): IDM2 A-Team <eea-edw-a-team-alerts@googlegroups.com>" \
      org.opencontainers.image.source="https://github.com/eea/eea.docker.postfix" \
      org.opencontainers.image.description="Minimal non-root SMTP smart-host relay"

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/smtprelay /smtprelay

ENV MTP_LISTEN_PORT=2525

USER 65532:65532

EXPOSE 2525

ENTRYPOINT ["/smtprelay"]
