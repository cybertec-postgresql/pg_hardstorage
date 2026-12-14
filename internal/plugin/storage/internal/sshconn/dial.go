package sshconn

import (
	"net"
	"time"

	"golang.org/x/crypto/ssh"
)

// Dial bounds both the TCP connection and the SSH handshake. A peer can
// accept TCP without responding to SSH, including during reconnect.
func Dial(address string, config *ssh.ClientConfig) (*ssh.Client, error) {
	dialer := net.Dialer{KeepAlive: 30 * time.Second}
	if config.Timeout > 0 {
		dialer.Deadline = time.Now().Add(config.Timeout)
	}
	raw, err := dialer.Dial("tcp", address)
	if err != nil {
		return nil, err
	}
	if err := raw.SetDeadline(dialer.Deadline); err != nil {
		_ = raw.Close()
		return nil, err
	}
	conn, channels, requests, err := ssh.NewClientConn(raw, address, config)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := raw.SetDeadline(time.Time{}); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return ssh.NewClient(conn, channels, requests), nil
}
