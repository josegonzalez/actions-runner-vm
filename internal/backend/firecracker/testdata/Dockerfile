# Guest image for the OCI integration test, matching the README example
FROM ubuntu:26.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd-sysv openssh-server ca-certificates curl tar sudo \
 && systemctl enable ssh \
 && rm -rf /var/lib/apt/lists/*
