#!/usr/bin/env bash
# Runs linux-service-e2e.sh in a container of Ubuntu 22.04 that boots its own
# systemd: version 249 lacks scope properties newer versions have. The
# container is privileged, as systemd manages its own cgroups in it. It works
# wherever Docker runs Linux containers; the binary must be a Linux one for
# their architecture.
#
# Usage: scripts/linux-service-container.sh <binary>
set -euo pipefail

bin=$1
here=$(cd "$(dirname "$0")" && pwd)

# Only what this run created is removed, by its ID.
image="" container=""
cleanup() {
	if [ -n "$container" ]; then docker rm --force "$container" > /dev/null || true; fi
	if [ -n "$image" ]; then docker rmi "$image" > /dev/null || true; fi
}
trap cleanup EXIT

# The label makes the image this run's own, also when its layers are cached.
image=$(docker build --quiet --label "run=$$-$(date +%s)" - <<'EOF'
FROM ubuntu:22.04
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq systemd systemd-sysv dbus dbus-user-session libpam-systemd sudo python3 iproute2 procps lsof
RUN useradd --create-home --shell /bin/bash runner && echo 'runner ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/runner
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
EOF
)
container=$(docker run --detach --privileged --cgroupns=private --tmpfs /run --tmpfs /tmp "$image")

state=""
for _ in $(seq 60); do
	state=$(docker exec "$container" systemctl is-system-running 2> /dev/null || true)
	case "$state" in running | degraded) break ;; esac
	sleep 0.5
done
case "$state" in
running | degraded) ;;
*)
	echo "FAIL: systemd did not start in the container: $state" >&2
	docker logs "$container" >&2
	exit 1
	;;
esac

docker cp --quiet "$bin" "$container:/opt/portside"
docker cp --quiet "$here/linux-service-e2e.sh" "$container:/opt/linux-service-e2e.sh"
docker exec "$container" systemctl --version
docker exec --user runner --workdir /home/runner --env USER=runner --env HOME=/home/runner "$container" bash /opt/linux-service-e2e.sh /opt/portside
