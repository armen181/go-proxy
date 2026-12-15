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

# Verify tun0 exists — without it we still start tinyproxy so healthcheck can fail visibly.
if ! ip link show tun0 >/dev/null 2>&1; then
  echo "entrypoint: warning: tun0 not up after 30s — starting tinyproxy anyway" >&2
fi

# Exec tinyproxy in foreground (PID 1 after this line).
exec tinyproxy -c /etc/tinyproxy/tinyproxy.conf -d
