//go:build linux

package integration

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"os/exec"
	"testing"

	"golang.org/x/crypto/ssh"
)

// e2eSSHServer is a minimal SSH server that runs "exec" requests with the
// local /bin/sh, so RunSSH is exercised end to end over a real SSH session.
func e2eSSHServer(t *testing.T, password string) (addr, fingerprint string) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() == "ops" && string(p) == password {
			return nil, nil
		}
		return nil, fmt.Errorf("denied")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, _ := nch.Accept()
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								r.Reply(false, nil)
								continue
							}
							n := binary.BigEndian.Uint32(r.Payload)
							cmdline := string(r.Payload[4 : 4+n])
							r.Reply(true, nil)
							c := exec.Command("/bin/sh", "-c", cmdline)
							c.Stdin, c.Stdout, c.Stderr = ch, ch, ch.Stderr()
							code := 0
							if err := c.Run(); err != nil {
								if ee, ok := err.(*exec.ExitError); ok {
									code = ee.ExitCode()
								} else {
									code = 127
								}
							}
							b := make([]byte, 4)
							binary.BigEndian.PutUint32(b, uint32(code))
							ch.SendRequest("exit-status", false, b)
							return
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String(), ssh.FingerprintSHA256(signer.PublicKey())
}

