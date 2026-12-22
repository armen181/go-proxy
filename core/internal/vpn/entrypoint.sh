#!/bin/sh
set -e
# Ensure auth file exists; openvpn --auth-user-pass requires it when bare.
# The volume /ovpn contains client.ovpn and auth.txt (ro).
OVPN="/ovpn/client.ovpn"
AUTH="/ovpn/auth.txt"
if [ ! -f "$OVPN" ]; then
  echo "entrypoint: $OVPN not found" >&2
  exit 1
fi
# The proxy secret is written by goproxyd into the same mounted dir. Without it
# the tinyproxy below would be open to anyone who can reach the port, so refuse.
PROXY_SECRET_FILE="/ovpn/proxy.secret"
if [ ! -s "$PROXY_SECRET_FILE" ]; then
  echo "entrypoint: $PROXY_SECRET_FILE missing; refusing to start an unauthenticated proxy" >&2
  exit 1
fi
PROXY_SECRET=$(tr -d '\r\n' < "$PROXY_SECRET_FILE")
# Ensure tinyproxy config listens on 0.0.0.0:1080 (ovpn redirect-gateway makes default route tun0).
cat > /etc/tinyproxy/tinyproxy.conf <<'CONF'
User tinyproxy
Group tinyproxy
Port 1080
Listen 0.0.0.0
Timeout 600
Allow 127.0.0.1
Allow 10.0.0.0/8
Allow 172.16.0.0/12
Allow 192.168.0.0/16
MaxClients 100
MinSpareServers 5
MaxSpareServers 20
StartServers 10
MaxRequestsPerChild 0
ViaProxyName "tinyproxy"
DisableViaHeader Yes
ConnectPort 443
ConnectPort 80
CONF
# Basic auth on the tunnel proxy: the host-side client sends
# http://goproxy:<secret>@127.0.0.1:<port>. Only goproxyd knows the secret.
printf 'BasicAuth goproxy %s\n' "$PROXY_SECRET" >> /etc/tinyproxy/tinyproxy.conf

# Start OpenVPN in background; auth file is optional (bare auth-user-pass handled above).
if [ -f "$AUTH" ]; then
  openvpn --config "$OVPN" --script-security 1 --auth-user-pass "$AUTH" &
else
  openvpn --config "$OVPN" --script-security 1 &
fi
OVPN_PID=$!

# Wait for tun0 to appear (up to 30s). OpenVPN creates tun0 once handshake succeeds.
for i in $(seq 1 30); do
  if ip link show tun0 >/dev/null 2>&1; then
    echo "entrypoint: tun0 up" >&2
    break
  fi
  # If openvpn already exited, surface its failure.
  if ! kill -0 "$OVPN_PID" 2>/dev/null; then
    echo "entrypoint: openvpn exited before tun0" >&2
    wait "$OVPN_PID" || true
    exit 1
  fi
  sleep 1
done

# Fail closed: without tun0 this container must not start a proxy. goproxyd
# then reports the account's egress as unavailable and fails over.
if ! ip link show tun0 >/dev/null 2>&1; then
  echo "entrypoint: tun0 not up after 30s; refusing to start" >&2
  kill "$OVPN_PID" 2>/dev/null || true
  exit 1
fi

# Egress lock: after tun0 is up, OUTPUT may only use tun0, loopback, replies to
# established flows, the OpenVPN remote(s) (so the tunnel can reconnect), and
# the resolvers in resolv.conf. Anything else is dropped, so traffic cannot leave
# the container unless it goes through the VPN.
lock_egress() {
  iptables -A OUTPUT -o lo -j ACCEPT || return 1
  iptables -A OUTPUT -o tun0 -j ACCEPT || return 1
  iptables -A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT || return 1
  # OpenVPN remote lines: "remote <host> [port] [proto]". Resolve each host now.
  awk '$1 == "remote" { print $2, ($3 ? $3 : 1194) }' "$OVPN" | while read -r host port; do
    for ip in $(getent hosts "$host" | awk '{print $1}' | sort -u); do
      iptables -A OUTPUT -d "$ip" -p udp --dport "$port" -j ACCEPT || exit 1
      iptables -A OUTPUT -d "$ip" -p tcp --dport "$port" -j ACCEPT || exit 1
    done
  done || return 1
  awk '$1 == "nameserver" { print $2 }' /etc/resolv.conf | while read -r ns; do
    iptables -A OUTPUT -d "$ns" -p udp --dport 53 -j ACCEPT || exit 1
    iptables -A OUTPUT -d "$ns" -p tcp --dport 53 -j ACCEPT || exit 1
  done || return 1
  iptables -P OUTPUT DROP || return 1
}
if ! lock_egress; then
  echo "entrypoint: could not apply egress lock; refusing to start" >&2
  kill "$OVPN_PID" 2>/dev/null || true
  exit 1
fi

# Run tinyproxy in the background and supervise both processes: the container
# must exit when OpenVPN exits, so Docker (and GoProxy's reconciler) restarts
# it instead of leaving a proxy up with no tunnel.
tinyproxy -c /etc/tinyproxy/tinyproxy.conf -d &
TINY_PID=$!
trap 'kill "$TINY_PID" "$OVPN_PID" 2>/dev/null || true' TERM INT
while kill -0 "$OVPN_PID" 2>/dev/null && kill -0 "$TINY_PID" 2>/dev/null; do
  sleep 2
done
if ! kill -0 "$OVPN_PID" 2>/dev/null; then
  echo "entrypoint: openvpn exited; stopping tinyproxy" >&2
  kill "$TINY_PID" 2>/dev/null || true
  wait "$OVPN_PID" 2>/dev/null || true
  exit 1
fi
echo "entrypoint: tinyproxy exited; stopping openvpn" >&2
kill "$OVPN_PID" 2>/dev/null || true
exit 1
