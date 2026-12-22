package ai

import (
	"strings"
	"testing"
)

func TestApplyEdit(t *testing.T) {
	old := "listen { ip *; port 6697; options { tls; }; };\nset { network-name \"x\"; };\n"
	got, err := applyEdit(old, map[string]any{"find": "listen { ip *; port 6697; options { tls; }; };", "replace": "listen { ip *; port 6697; options { tls; }; };\nlisten { ip *; port 6667; };"})
	if err != nil || !strings.Contains(got, "port 6667; };\nset") {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := applyEdit(old, map[string]any{"find": "port 7000"}); err == nil || !strings.Contains(err.Error(), "does not occur") {
		t.Errorf("missing text: %v", err)
	}
	if _, err := applyEdit("a\na\n", map[string]any{"find": "a", "replace": "b"}); err == nil || !strings.Contains(err.Error(), "2 times") {
		t.Errorf("ambiguous: %v", err)
	}
	if got, _ := applyEdit("a\na\n", map[string]any{"find": "a", "replace": "b", "replace_all": true}); got != "b\nb\n" {
		t.Errorf("replace_all: %q", got)
	}
	if got, _ := applyEdit(old, map[string]any{"new_content": "x\n"}); got != "x\n" {
		t.Errorf("new_content: %q", got)
	}
}

func TestUnifiedDiff(t *testing.T) {
	a := "one\ntwo\nthree\nfour\nfive\n"
	b := "one\ntwo\nthree and a half\nfour\nfive\nsix\n"
	d := unifiedDiff(a, b, "/etc/x.conf")
	for _, want := range []string{"- three\n", "+ three and a half\n", "+ six\n", "  two\n", "--- /etc/x.conf"} {
		if !strings.Contains(d, want) {
			t.Errorf("diff lacks %q:\n%s", want, d)
		}
	}
	if strings.Contains(d, "- one") || strings.Contains(d, "+ one") {
		t.Errorf("unchanged lines marked as changed:\n%s", d)
	}
}

func TestSecretPaths(t *testing.T) {
	for _, p := range []string{"/etc/shadow", "/etc/ssh/ssh_host_ed25519_key", "/root/.ssh/id_ed25519", "/etc/ssl/private/site.key", "/home/ircd/unrealircd/conf/tls/server.key.pem", "/etc/letsencrypt/live/x/privkey.pem", "/etc/nexus-agent/agent.key"} {
		if !secretPath(p) {
			t.Errorf("%s should be refused", p)
		}
	}
	for _, p := range []string{"/etc/nginx/nginx.conf", "/home/ircd/unrealircd/conf/unrealircd.conf", "/etc/ssh/sshd_config", "/etc/ssh/ssh_host_ed25519_key.pub", "/root/.ssh/authorized_keys", "/etc/letsencrypt/live/x/fullchain.pem"} {
		if secretPath(p) {
			t.Errorf("%s should be allowed", p)
		}
	}
	if _, err := checkPath(map[string]any{"path": "/etc/../etc/shadow"}); err == nil {
		t.Error("'..' accepted")
	}
}
