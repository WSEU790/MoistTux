//go:build !windows

// The test SSH server runs commands with /bin/sh.

package deploy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/WSEU790/MoistTux/internal/core/events"
	"github.com/WSEU790/MoistTux/internal/core/secrets"
	"github.com/WSEU790/MoistTux/internal/core/store"
)

// testSSHServer is a minimal SSH server that runs "exec" requests with the
// local /bin/sh, so RunSSH is exercised end to end over a real SSH session.
func testSSHServer(t *testing.T, password string) (addr, fingerprint string) {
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

func TestRunSSH(t *testing.T) {
	addr, fp := testSSHServer(t, "s3cret-pw")
	host, portS, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portS)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prot, _ := secrets.NewFileKey(dir)
	m := NewManager(nil, st, events.New(), prot, log.New(io.Discard, "", 0))
	ctx := context.Background()
	srv := &store.Server{Name: "misst", Address: host, Port: 7443}
	if err := st.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	save := func(pw, hostKey string) {
		c, err := m.sealFor(Request{Host: host, SSHPort: port, User: "ops", Password: pw, HostKey: hostKey})
		if err != nil {
			t.Fatal(err)
		}
		c.ServerID = srv.ID
		if err := st.PutSSHCredential(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	// No saved login.
	if _, err := m.RunSSH(ctx, srv.ID, "true", true, 10*time.Second); err == nil || !strings.Contains(err.Error(), "no SSH login is saved") {
		t.Fatalf("without a login: %v", err)
	}
	save("s3cret-pw", fp)
	if l := m.SavedLabel(ctx, srv.ID); l != fmt.Sprintf("ops@%s:%d (password)", host, port) {
		t.Errorf("label %q", l)
	}

	// Root path (the test server runs commands as this process's user).
	res, err := m.RunSSH(ctx, srv.ID, `echo "it's here"; echo oops >&2; exit 3`, true, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "it's here\n" || res.Stderr != "oops\n" || res.ExitCode != 3 || res.User != "ops" {
		t.Fatalf("result %+v", res)
	}
	// Quotes and shell syntax arrive intact (one sh -c word).
	if res, err := m.RunSSH(ctx, srv.ID, `printf '%s|' a 'b c' "d'e"`, false, 10*time.Second); err != nil || res.Stdout != "a|b c|d'e|" || res.Privilege != "none" {
		t.Fatalf("quoting: %+v %v", res, err)
	}

	// Every command is audited, without the password.
	entries, _ := st.ListAudit(ctx, 50, 0, "ssh.command")
	if len(entries) != 2 {
		t.Fatalf("%d audit entries", len(entries))
	}
	b, _ := json.Marshal(entries)
	if strings.Contains(string(b), "s3cret-pw") {
		t.Fatal("the password reached the audit log")
	}

	// A changed host key is refused.
	save("s3cret-pw", "SHA256:not-the-real-key")
	if _, err := m.RunSSH(ctx, srv.ID, "true", true, 10*time.Second); err == nil || !strings.Contains(err.Error(), "host key changed") {
		t.Fatalf("host key: %v", err)
	}
	// A wrong password gives a clear error.
	save("wrong", fp)
	if _, err := m.RunSSH(ctx, srv.ID, "true", true, 10*time.Second); err == nil || !strings.Contains(err.Error(), "refused the saved SSH login") {
		t.Fatalf("wrong password: %v", err)
	}
}
