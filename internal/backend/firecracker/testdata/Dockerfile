# Guest image for the OCI integration test, matching the README example
FROM ubuntu:26.04 AS base
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd-sysv openssh-server ca-certificates curl tar sudo \
 && systemctl enable ssh \
 && rm -rf /var/lib/apt/lists/*

# Guest image for the user data integration test
FROM base AS cloud-init
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends cloud-init lsb-release \
 && rm -rf /var/lib/apt/lists/*

# Built by default
FROM base
