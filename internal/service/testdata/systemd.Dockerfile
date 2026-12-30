# A machine with systemd as its first process, for the system tests.
# sysctl and udev are masked: in a privileged container they would set values of the host.
FROM debian:12
ARG PACKAGES=""
RUN apt-get update -qq \
 && apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus dbus-user-session libpam-systemd ca-certificates $PACKAGES >/dev/null \
 && useradd -m ada \
 && ln -sf /dev/null /etc/systemd/system/systemd-sysctl.service \
 && ln -sf /dev/null /etc/systemd/system/systemd-udevd.service \
 && ln -sf /dev/null /etc/systemd/system/systemd-udev-trigger.service
CMD ["/sbin/init"]
