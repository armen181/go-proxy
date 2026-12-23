//go:build !linux

package main

import "net"

func listenAdmin(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }
