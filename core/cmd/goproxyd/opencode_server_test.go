package main

import (
	"net"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The address a PC's opencode signs in to must be one that PC can reach. The
// GoProxy host often has many interfaces (Docker bridges, VPN veths), so the
// first non-loopback one is a guess; the route toward the PC is not.
func TestMachineOpencodeServerFollowsRouteToPC(t *testing.T) {
	cases := []struct {
		name string
		s    config.Settings
		pc   string
		want string
	}{
		{
			name: "public URL wins",
			s:    config.Settings{ProxyBind: "0.0.0.0", ProxyPort: 4880, Opencode: config.OpencodeSettings{PublicURL: "http://gp.lan:4880"}},
			pc:   "192.168.1.20",
			want: "http://gp.lan:4880/console",
		},
		{
			name: "all interfaces: local address of the route to the PC",
			s:    config.Settings{ProxyBind: "0.0.0.0", ProxyPort: 4880},
			pc:   "127.0.0.1",
			want: "http://127.0.0.1:4880/console",
		},
		{
			name: "specific bind address is what the PC must use",
			s:    config.Settings{ProxyBind: "192.168.1.144", ProxyPort: 4880},
			pc:   "192.168.1.20",
			want: "http://192.168.1.144:4880/console",
		},
		{
			name: "loopback-only proxy cannot serve a LAN PC",
			s:    config.Settings{ProxyBind: "127.0.0.1", ProxyPort: 4880},
			pc:   "192.168.1.20",
			want: "",
		},
		{
			name: "loopback-only proxy still serves the GoProxy host itself",
			s:    config.Settings{ProxyBind: "127.0.0.1", ProxyPort: 4880},
			pc:   "127.0.0.1",
			want: "http://127.0.0.1:4880/console",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := machineOpencodeServer(c.s, net.ParseIP(c.pc)); got != c.want {
				t.Fatalf("machineOpencodeServer = %q, want %q", got, c.want)
			}
		})
	}
}
