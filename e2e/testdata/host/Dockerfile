# A deployment host for the e2e tests: Ubuntu or Debian booting systemd, with sshd and a
# `deploy` user that has sudo with a password, as on a fresh VPS. `local-deploy init`
# installs everything else: Docker, nginx, Certbot and the helper.
ARG BASE=ubuntu:24.04
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        systemd systemd-sysv dbus openssh-server sudo curl ca-certificates iproute2 \
    && rm -rf /var/lib/apt/lists/* \
    && systemctl enable ssh \
    && useradd -m -s /bin/bash deploy \
    && echo 'deploy:e2e-sudo-password' | chpasswd \
    && usermod -aG sudo deploy \
    && install -d -m 0700 -o deploy -g deploy /home/deploy/.ssh
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
