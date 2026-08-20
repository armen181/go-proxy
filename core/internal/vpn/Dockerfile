FROM alpine:3.19
RUN apk add --no-cache openvpn iptables tinyproxy curl iproute2
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
# tinyproxy default config listens on 0.0.0.0:8888; ensure 1080
RUN sed -i 's/^Port .*/Port 1080/' /etc/tinyproxy/tinyproxy.conf 2>/dev/null || echo "Port 1080" >> /etc/tinyproxy/tinyproxy.conf; \
    grep -q "^Listen " /etc/tinyproxy/tinyproxy.conf 2>/dev/null && sed -i 's/^Listen .*/Listen 0.0.0.0/' /etc/tinyproxy/tinyproxy.conf || echo "Listen 0.0.0.0" >> /etc/tinyproxy/tinyproxy.conf; \
    grep -q "^Allow " /etc/tinyproxy/tinyproxy.conf && sed -i 's/^Allow .*/Allow 127.0.0.1/' /etc/tinyproxy/tinyproxy.conf || true
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD curl -sf --max-time 5 https://api.ipify.org >/dev/null || exit 1
EXPOSE 1080
ENTRYPOINT ["/entrypoint.sh"]
