package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxOtherGoProxies = 8

// OtherGoProxy is a GoProxy on another computer: a name and the host:port of
// its proxy.
type OtherGoProxy struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

func (o OtherGoProxy) validate() error {
	if n := utf8.RuneCountInString(strings.TrimSpace(o.Name)); n < 1 || n > 40 {
		return fmt.Errorf("the name of another GoProxy must have 1 to 40 characters")
	}
	host, port, err := net.SplitHostPort(o.Address)
	n, perr := strconv.Atoi(port)
	if err != nil || perr != nil || host == "" || strings.ContainsAny(host, "/@?# ") || n < 1 || n > 65535 {
		return fmt.Errorf("the address of %s must look like 192.168.1.20:%d", o.Name, DefaultProxyPort)
	}
	return nil
}
