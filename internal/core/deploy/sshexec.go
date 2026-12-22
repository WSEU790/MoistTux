package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSHResult is the outcome of one command run over SSH with a saved login.
type SSHResult struct {
	User       string `json:"user"`
	Host       string `json:"host"`
	Privilege  string `json:"privilege"` // root login | passwordless sudo | sudo with password | none
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"duration_ms"`
}

// SavedLabel describes the saved login for a server ("deploy@203.0.113.5:22,
// password"), or "" when none is saved. It reveals no secret.
func (m *Manager) SavedLabel(ctx context.Context, serverID string) string {
	c, err := m.st.GetSSHCredential(ctx, serverID)
	if err != nil || c == nil {
		return ""
	}
	kind := "password"
	if c.AuthKind == "key" {
		kind = "private key"
	}
	return fmt.Sprintf("%s@%s:%d (%s)", c.User, c.Host, c.Port, kind)
}

func sshAuth(req Request) ([]ssh.AuthMethod, error) {
	var auths []ssh.AuthMethod
	if req.PrivateKey != "" {
		var signer ssh.Signer
		var err error
		if req.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(req.PrivateKey), []byte(req.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(req.PrivateKey))
		}
		if err != nil {
			return nil, fmt.Errorf("the saved private key cannot be read: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if req.Password != "" {
		pw := req.Password
		auths = append(auths, ssh.Password(pw), ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
			ans := make([]string, len(qs))
			for i := range qs {
				ans[i] = pw
			}
			return ans, nil
		}))
	}
	if len(auths) == 0 {
		return nil, errors.New("the saved login has no password or key")
	}
	return auths, nil
}

// shellQuote quotes s as one POSIX shell word.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// RunSSH runs one command on a server over SSH with the login the operator
// saved, verifying the pinned host key. With root, it uses the root login or
// sudo (the sudo password is written to stdin, never put on the command
// line). The caller is responsible for the operator's approval. Credentials
// never leave this function.
func (m *Manager) RunSSH(ctx context.Context, serverID, command string, root bool, timeout time.Duration) (*SSHResult, error) {
	req := Request{ServerID: serverID}
	if err := m.loadSaved(ctx, &req); err != nil {
		return nil, err
	}
	defer func() { req.Password, req.PrivateKey, req.Passphrase, req.SudoPass = "", "", "", "" }()
	client, addr, err := dialReq(ctx, req)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	r := &remote{c: client}
	res := &SSHResult{User: req.User, Host: addr, Privilege: "none"}
	if root {
		out, _, _, err := r.run(ctx, "id -u", nil, false, 20*time.Second)
		if err != nil {
			return nil, err
		}
		r.root = strings.TrimSpace(out) == "0"
		switch {
		case r.root:
			res.Privilege = "root login"
		default:
			if _, _, code, _ := r.run(ctx, "sudo -n true", nil, false, 20*time.Second); code == 0 {
				r.sudoMode, res.Privilege = "nopasswd", "passwordless sudo"
			} else {
				pass := req.SudoPass
				if pass == "" {
					pass = req.Password
				}
				if pass == "" {
					return nil, fmt.Errorf("sudo on the server needs a password and the saved login for %s has none", req.User)
				}
				r.sudoMode, r.sudoPass, res.Privilege = "password", pass, "sudo with password"
			}
		}
	}
	start := time.Now()
	stdout, stderr, code, err := r.run(ctx, "sh -c "+shellQuote(command), nil, root, timeout)
	res.DurationMS = time.Since(start).Milliseconds()
	res.Stdout, res.Stderr, res.ExitCode = stdout, stderr, code
	detail := map[string]any{"command": command, "root": root, "user": req.User, "host": addr, "exit_code": code, "duration_ms": res.DurationMS}
	if err != nil {
		detail["error"] = err.Error()
	}
	_ = m.st.Audit(context.Background(), "nexus", "ssh.command", serverID, detail)
	if err != nil {
		return res, err
	}
	if root && r.sudoMode == "password" && code != 0 && strings.Contains(stderr, "incorrect password") {
		return res, errors.New("sudo rejected the saved password")
	}
	return res, nil
}

// SaveLogin seals and stores an SSH login for a server (used for repairs and
// the AI's approved SSH commands). hostKey is the SHA256 fingerprint the
// operator confirmed.
func (m *Manager) SaveLogin(ctx context.Context, serverID, host string, port int, user, password, privateKey, hostKey string) error {
	if port == 0 {
		port = 22
	}
	c, err := m.sealFor(Request{Host: host, SSHPort: port, User: user, Password: password, PrivateKey: privateKey, HostKey: hostKey})
	if err != nil {
		return err
	}
	c.ServerID = serverID
	if err := m.st.PutSSHCredential(ctx, c); err != nil {
		return err
	}
	_ = m.st.Audit(ctx, "operator", "ssh.credentials.save", serverID, map[string]any{"user": user, "host": host, "port": port, "auth": c.AuthKind})
	return nil
}

// dialReq connects with the login in req, verifying the pinned host key.
func dialReq(ctx context.Context, req Request) (*ssh.Client, string, error) {
	auths, err := sshAuth(req)
	if err != nil {
		return nil, "", err
	}
	if req.HostKey == "" {
		return nil, "", errors.New("the saved login has no pinned host key; save the login again from the server's page")
	}
	want := req.HostKey
	cfg := &ssh.ClientConfig{
		User: req.User, Auth: auths, Timeout: 15 * time.Second, HostKeyAlgorithms: hostKeyAlgos,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if got := ssh.FingerprintSHA256(key); got != want {
				return fmt.Errorf("SSH host key changed: expected %s, server presented %s; not connecting", want, got)
			}
			return nil
		},
	}
	port := req.SSHPort
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(req.Host, strconv.Itoa(port))
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("SSH is not reachable at %s from this PC: %w", addr, err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, "", fmt.Errorf("the server refused the saved SSH login for %s (password logins may be turned off; save a key-based login): %w", req.User, err)
		}
		return nil, "", fmt.Errorf("SSH connection to %s failed: %w", addr, err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	return client, addr, nil
}

// TestAndSaveLogin checks that a login works (and, for root access, that sudo
// accepts it) before sealing and saving it for the server.
func (m *Manager) TestAndSaveLogin(ctx context.Context, serverID, host string, port int, user, password, privateKey, passphrase, sudoPass, hostKey string) (string, error) {
	if port == 0 {
		port = 22
	}
	req := Request{ServerID: serverID, Host: host, SSHPort: port, User: user, Password: password, PrivateKey: privateKey, Passphrase: passphrase, SudoPass: sudoPass, HostKey: hostKey}
	client, _, err := dialReq(ctx, req)
	if err != nil {
		return "", err
	}
	defer client.Close()
	r := &remote{c: client}
	out, _, _, err := r.run(ctx, "id -u", nil, false, 20*time.Second)
	if err != nil {
		return "", err
	}
	privilege := "root login"
	if strings.TrimSpace(out) != "0" {
		if _, _, code, _ := r.run(ctx, "sudo -n true", nil, false, 20*time.Second); code == 0 {
			privilege = "passwordless sudo"
		} else {
			pass := sudoPass
			if pass == "" {
				pass = password
			}
			r.sudoMode, r.sudoPass = "password", pass
			if _, _, code, _ := r.run(ctx, "-k true", nil, true, 20*time.Second); pass == "" || code != 0 {
				return "", errors.New("the login works, but sudo did not accept the password, so NEXUS could not run root commands with it; enter the sudo password")
			}
			privilege = "sudo with password"
		}
	}
	c, err := m.sealFor(req)
	if err != nil {
		return "", err
	}
	c.ServerID = serverID
	if err := m.st.PutSSHCredential(ctx, c); err != nil {
		return "", err
	}
	_ = m.st.Audit(ctx, "operator", "ssh.credentials.save", serverID, map[string]any{"user": user, "host": host, "port": port, "auth": c.AuthKind, "privilege": privilege})
	return privilege, nil
}
