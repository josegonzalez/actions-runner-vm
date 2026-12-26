# Image of the instances in the integration test of the user that runs jobs. The test
# starts containers from it, so it needs no init.
FROM ubuntu:24.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends sudo \
 && rm -rf /var/lib/apt/lists/*
