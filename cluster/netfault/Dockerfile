# The node agent that injects network faults for IncidentBench. It runs on
# every node with the host's PID namespace and enters a target pod's network
# namespace with nsenter, so the tc and iptables binaries come from this image
# and the target's image needs neither.
FROM alpine:3.22
RUN apk add --no-cache iproute2 iptables util-linux-misc
COPY netfault /usr/local/bin/netfault
# Exits at once on SIGTERM; faults are added and cleared by `kubectl exec`.
CMD ["sh", "-c", "trap 'exit 0' TERM; sleep infinity & wait"]
