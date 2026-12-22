package ai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/WSEU790/MoistTux/internal/protocol"
)

// read_file and edit_file: configuration files on a server, through the
// agent's root helper when it works, otherwise over SSH with the saved login.
// Edits always need the operator's approval, which shows the exact diff;
// NEXUS backs the file up, writes the new content atomically keeping owner
// and mode, runs an optional check command and restores the backup when the
// check fails.

const maxFileBytes = 512 << 10

var reAbsPath = regexp.MustCompile(`^/[A-Za-z0-9._@+:,=/ -]{1,500}$`)

// secretPath reports files whose content must not reach the model.
func secretPath(p string) bool {
	p = path.Clean(p)
	base := path.Base(p)
	switch {
	case p == "/etc/shadow" || p == "/etc/gshadow" || p == "/etc/shadow-" || p == "/etc/gshadow-" || p == "/etc/sudoers.d/nexus-agent":
		return true
	case strings.HasPrefix(p, "/etc/ssh/ssh_host_") && !strings.HasSuffix(p, ".pub"):
		return true
	case strings.HasPrefix(base, "id_") && !strings.HasSuffix(base, ".pub"):
		return true
	case strings.HasSuffix(base, ".key") || strings.Contains(base, ".key.") || strings.Contains(base, "privkey") || strings.Contains(base, "private") ||
		(strings.HasSuffix(base, ".pem") && (strings.Contains(p, "private") || strings.Contains(base, "key"))):
		return true
	case strings.HasPrefix(p, "/etc/nexus-agent/") || strings.HasPrefix(p, "/var/lib/nexus"):
		return true
	case strings.Contains(p, "/.ssh/") && base != "authorized_keys" && base != "known_hosts" && base != "config":
		return true
	}
	return false
}

func checkPath(a map[string]any) (string, error) {
	p := strings.TrimSpace(str(a, "path"))
	if !reAbsPath.MatchString(p) || strings.Contains(p, "..") {
		return "", errors.New("path must be an absolute file path without '..'")
	}
	if secretPath(p) {
		return "", fmt.Errorf("%s holds secrets (keys or password hashes); NEXUS does not read or edit it through the AI", p)
	}
	return path.Clean(p), nil
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// serverRun runs a NEXUS-built command as root: through the agent's helper
// when it is available, otherwise over SSH with the saved login.
func serverRun(ctx context.Context, env *Env, cmd string, timeout int) (stdout, stderr string, code int, via string, err error) {
	helperOK := env.Client != nil && env.Server.Health != nil && env.Server.Health.HelperOK && env.Server.Info != nil && env.Server.Info.MachineID != ""
	if helperOK {
		nb := make([]byte, 16)
		if _, err := rand.Read(nb); err != nil {
			return "", "", -1, "", err
		}
		g := protocol.ShellGrant{V: 1, MachineID: env.Server.Info.MachineID, Command: cmd, Nonce: hex.EncodeToString(nb), Expires: time.Now().Add(2 * time.Minute).Unix(), TimeoutSec: timeout, ApprovedBy: "nexus"}
		raw, err := json.Marshal(g)
		if err != nil {
			return "", "", -1, "", err
		}
		sig, err := env.Deps.Fleet.SignGrant(raw)
		if err != nil {
			return "", "", -1, "", err
		}
		var res protocol.CommandResult
		err = env.Client.Post(ctx, "/v1/shell/run", protocol.ShellRunRequest{Token: base64.StdEncoding.EncodeToString(raw), Sig: sig}, &res)
		if err == nil {
			return res.Stdout, res.Stderr, res.ExitCode, "agent", nil
		}
		// The agent refused (for example it predates shell grants or does not
		// trust this NEXUS key): use SSH when a login is saved.
		if !strings.Contains(err.Error(), "shell_refused") || !hasSSH(ctx, env) {
			return "", "", -1, "agent", err
		}
	}
	if hasSSH(ctx, env) {
		so, se, c, err := env.Deps.SSHExec(ctx, env.Server.ID, cmd, true, time.Duration(timeout)*time.Second)
		return so, se, c, "ssh", err
	}
	return "", "", -1, "", fmt.Errorf("NEXUS cannot run root commands on %s: the agent's privileged helper is unavailable and no SSH login is saved (save one in the server's settings, or repair the agent)", env.Server.Name)
}

func hasSSH(ctx context.Context, env *Env) bool {
	return env.Deps.SSHExec != nil && env.Deps.SavedLogin != nil && env.Deps.SavedLogin(ctx, env.Server.ID) != ""
}

// readRemote returns a file's content (base64 over the wire, so bytes and
// trailing newlines are exact).
func readRemote(ctx context.Context, env *Env, p string) (string, string, error) {
	cmd := fmt.Sprintf(`f=%s; [ -f "$f" ] || { echo "no such file" >&2; exit 4; }; s=$(stat -c %%s -- "$f"); [ "$s" -le %d ] || { echo "file is $s bytes, larger than %d" >&2; exit 5; }; base64 -w0 -- "$f"`, shq(p), maxFileBytes, maxFileBytes)
	so, se, code, via, err := serverRun(ctx, env, cmd, 60)
	if err != nil {
		return "", via, err
	}
	if code != 0 {
		return "", via, fmt.Errorf("cannot read %s: %s", p, strings.TrimSpace(se))
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(so))
	if err != nil {
		return "", via, fmt.Errorf("cannot decode %s: %w", p, err)
	}
	return string(b), via, nil
}

// applyEdit returns the new content for an edit_file call.
func applyEdit(old string, a map[string]any) (string, error) {
	if nc, ok := a["new_content"].(string); ok && nc != "" {
		if str(a, "find") != "" {
			return "", errors.New("give either find/replace or new_content, not both")
		}
		return nc, nil
	}
	find := str(a, "find")
	if find == "" {
		return "", errors.New("give the exact text to find (copy it from read_file) and its replacement, or new_content for the whole file")
	}
	replace, _ := a["replace"].(string)
	n := strings.Count(old, find)
	all, _ := a["replace_all"].(bool)
	switch {
	case n == 0:
		return "", errors.New("the text to find does not occur in the file; read_file it again and copy the exact lines, including indentation")
	case n > 1 && !all:
		return "", fmt.Errorf("the text to find occurs %d times; include more surrounding lines to make it unique, or set replace_all", n)
	}
	return strings.ReplaceAll(old, find, replace), nil
}

// unifiedDiff renders a compact line diff with 3 lines of context.
func unifiedDiff(a, b, name string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	// Trim the common head and tail, then diff the middle with LCS (bounded).
	h := 0
	for h < len(al) && h < len(bl) && al[h] == bl[h] {
		h++
	}
	t := 0
	for t < len(al)-h && t < len(bl)-h && al[len(al)-1-t] == bl[len(bl)-1-t] {
		t++
	}
	am, bm := al[h:len(al)-t], bl[h:len(bl)-t]
	type op struct {
		k byte
		s string
	}
	var ops []op
	if len(am)*len(bm) <= 4_000_000 {
		dp := make([][]int, len(am)+1)
		for i := range dp {
			dp[i] = make([]int, len(bm)+1)
		}
		for i := len(am) - 1; i >= 0; i-- {
			for j := len(bm) - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else {
					dp[i][j] = max(dp[i+1][j], dp[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < len(am) || j < len(bm) {
			switch {
			case i < len(am) && j < len(bm) && am[i] == bm[j]:
				ops = append(ops, op{' ', am[i]})
				i, j = i+1, j+1
			case j < len(bm) && (i == len(am) || dp[i][j+1] >= dp[i+1][j]):
				ops = append(ops, op{'+', bm[j]})
				j++
			default:
				ops = append(ops, op{'-', am[i]})
				i++
			}
		}
	} else {
		for _, s := range am {
			ops = append(ops, op{'-', s})
		}
		for _, s := range bm {
			ops = append(ops, op{'+', s})
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s (current)\n+++ %s (after the change)\n@@ line %d @@\n", name, name, h+1)
	for k := max(0, h-3); k < h; k++ {
		out.WriteString("  " + al[k] + "\n")
	}
	for _, o := range ops {
		out.WriteString(string(o.k) + " " + o.s + "\n")
	}
	for k := len(al) - t; k < min(len(al), len(al)-t+3); k++ {
		out.WriteString("  " + al[k] + "\n")
	}
	s := out.String()
	if len(s) > 12000 {
		s = s[:12000] + "\n… (diff truncated)"
	}
	return s
}

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:8]) }

func registerFileTools(r *Registry) {
	r.Add(&Tool{
		Name: "read_file", Risk: RiskRead, NoAgent: true, Timeout: 90 * time.Second,
		Description: "Read a text file on the server as root, e.g. a service's configuration (/etc/nginx/nginx.conf, /etc/unrealircd/unrealircd.conf, /home/ircd/unrealircd/conf/unrealircd.conf). Use it before edit_file to see the exact current text. Works through the agent or, when that cannot run root commands, over SSH with the saved login. Files with secrets (private keys, password hashes) are refused. Up to 512 KB; long files are returned around the requested line range.",
		Params: []Param{
			{Name: "path", Type: "string", Required: true, MaxLen: 500, Description: "Absolute path of the file"},
			{Name: "start_line", Type: "integer", Min: fptr(1), Default: 1, Description: "First line to return (for long files)"},
			{Name: "max_lines", Type: "integer", Min: fptr(1), Max: fptr(2000), Default: 400, Description: "Number of lines to return"},
		},
		Check: func(a map[string]any) error { _, err := checkPath(a); return err },
		Exec: func(ctx context.Context, env *Env, a map[string]any) (any, error) {
			p, err := checkPath(a)
			if err != nil {
				return nil, err
			}
			content, via, err := readRemote(ctx, env, p)
			if err != nil {
				return nil, err
			}
			lines := strings.Split(content, "\n")
			start, n := 1, 400
			if v, ok := a["start_line"].(int); ok {
				start = v
			}
			if v, ok := a["max_lines"].(int); ok {
				n = v
			}
			if start > len(lines) {
				start = len(lines)
			}
			end := min(len(lines), start-1+n)
			var b strings.Builder
			for i := start - 1; i < end; i++ {
				fmt.Fprintf(&b, "%5d  %s\n", i+1, lines[i])
			}
			return map[string]any{"path": p, "via": via, "total_lines": len(lines), "bytes": len(content), "showing": fmt.Sprintf("lines %d-%d", start, end), "content": b.String(),
				"note": "line numbers are added for reference; they are not part of the file. Copy text for edit_file without them."}, nil
		},
	})

	r.Add(&Tool{
		Name: "edit_file", Risk: RiskHigh, NoAgent: true, Timeout: 5 * time.Minute,
		Description: "Change a text file on the server (configuration files such as unrealircd.conf, nginx sites, sshd_config drop-ins). Read the file with read_file first, then give the exact text to find (unique in the file, copied without line numbers) and its replacement; or new_content to replace a small file completely. " +
			"The operator approves the change after seeing the exact diff. NEXUS backs up the file (path.nexus-<time>.bak), writes the new content keeping owner and permissions, and, if you give check_command (e.g. 'nginx -t', 'sshd -t', 'unrealircd configtest' or '/home/ircd/unrealircd/unrealircd configtest'), runs it and restores the backup automatically if it fails. Restart or reload the service afterwards with the matching tool, then verify.",
		Params: []Param{
			{Name: "path", Type: "string", Required: true, MaxLen: 500, Description: "Absolute path of the file"},
			{Name: "find", Type: "string", MaxLen: 20000, Description: "Exact existing text to replace (must be unique unless replace_all)"},
			{Name: "replace", Type: "string", MaxLen: 20000, Description: "Replacement text (empty deletes the found text)"},
			{Name: "replace_all", Type: "boolean", Default: false, Description: "Replace every occurrence of find"},
			{Name: "new_content", Type: "string", MaxLen: 200000, Description: "Complete new file content (instead of find/replace)"},
			{Name: "check_command", Type: "string", MaxLen: 300, Description: "Command that validates the new file (exit 0 = valid); on failure the backup is restored"},
			{Name: "reason", Type: "string", Required: true, MaxLen: 500, Description: "Why the change is needed"},
		},
		Check: func(a map[string]any) error {
			if _, err := checkPath(a); err != nil {
				return err
			}
			if c := str(a, "check_command"); c != "" {
				if why := protocol.ShellBlocked(c); why != "" {
					return fmt.Errorf("check_command refused: looks like %s", why)
				}
			}
			if str(a, "find") == "" && str(a, "new_content") == "" {
				return errors.New("give find and replace (copy the exact text from read_file), or new_content")
			}
			return nil
		},
		Describe: func(a map[string]any) string { return "edit " + str(a, "path") + ": " + str(a, "reason") },
		Preview: func(ctx context.Context, env *Env, a map[string]any) (*Impact, error) {
			p, _ := checkPath(a)
			old, via, err := readRemote(ctx, env, p)
			if err != nil {
				return nil, err
			}
			nc, err := applyEdit(old, a)
			if err != nil {
				return nil, err
			}
			if nc == old {
				return nil, errors.New("the change would leave the file unchanged")
			}
			check := str(a, "check_command")
			imp := &Impact{
				Summary: fmt.Sprintf("Edit %s on %s", p, env.Server.Name),
				Effects: []string{
					"Change (exact diff):\n" + unifiedDiff(old, nc, p),
					"Reason given: " + str(a, "reason"),
					"A backup is saved next to the file as " + p + ".nexus-<time>.bak; owner and permissions are kept. Runs as root via " + via + ".",
				},
				Rollback:  "Copy the .nexus-*.bak backup back over the file, or ask the AI to restore it.",
				Evidence:  map[string]any{"bytes_before": len(old), "bytes_after": len(nc), "content_sha": sum(old)},
				NoConfirm: true,
			}
			if check != "" {
				imp.Effects = append(imp.Effects, "Then runs the check: "+check+" — if it fails, the backup is restored automatically.")
			} else {
				imp.Risks = append(imp.Risks, "no check command was given, so the new file is not validated before the service uses it")
			}
			return imp, nil
		},
		Exec: func(ctx context.Context, env *Env, a map[string]any) (any, error) {
			if !env.HumanApproved {
				return nil, errors.New("file edits run only after a person approves the diff")
			}
			p, err := checkPath(a)
			if err != nil {
				return nil, err
			}
			old, via, err := readRemote(ctx, env, p)
			if err != nil {
				return nil, err
			}
			nc, err := applyEdit(old, a)
			if err != nil {
				return nil, fmt.Errorf("the file changed since the approval was requested and the edit no longer applies: %w", err)
			}
			if len(nc) > maxFileBytes {
				return nil, errors.New("the new content is larger than 512 KB")
			}
			ts := time.Now().Format("20060102-150405")
			bak := p + ".nexus-" + ts + ".bak"
			tmp := p + ".nexus-" + ts + ".tmp"
			write := fmt.Sprintf(`set -e; f=%s; b=%s; t=%s
cp -p -- "$f" "$b"
printf '%%s' %s | base64 -d > "$t"
chown --reference="$f" -- "$t"; chmod --reference="$f" -- "$t"
mv -f -- "$t" "$f"
sha256sum -- "$f" | cut -c1-16`, shq(p), shq(bak), shq(tmp), shq(base64.StdEncoding.EncodeToString([]byte(nc))))
			so, se, code, via2, err := serverRun(ctx, env, write, 120)
			if err != nil {
				return nil, err
			}
			if code != 0 {
				_, _, _, _, _ = serverRun(ctx, env, "rm -f -- "+shq(tmp), 30)
				return map[string]any{"status": "failed", "error": strings.TrimSpace(se), "note": "the original file was not changed"}, nil
			}
			out := map[string]any{"status": "written", "path": p, "backup": bak, "via": via2, "read_via": via, "sha256_prefix": strings.TrimSpace(so),
				"diff": unifiedDiff(old, nc, p)}
			if check := str(a, "check_command"); check != "" {
				cso, cse, ccode, _, cerr := serverRun(ctx, env, check+" 2>&1", 120)
				out["check_command"], out["check_exit_code"], out["check_output"] = check, ccode, strings.TrimSpace(cso+"\n"+cse)
				if cerr != nil || ccode != 0 {
					_, rse, rcode, _, rerr := serverRun(ctx, env, fmt.Sprintf(`cp -p -- %s %s`, shq(bak), shq(p)), 60)
					out["status"] = "check_failed_restored"
					if rerr != nil || rcode != 0 {
						out["status"] = "check_failed_restore_failed"
						out["restore_error"] = fmt.Sprint(rerr, " ", strings.TrimSpace(rse))
					}
					return out, nil
				}
				out["status"] = "written_and_checked"
			}
			out["next"] = "reload or restart the service so it uses the new file, then verify (e.g. inspect_open_ports, probe_endpoint, service logs)"
			return out, nil
		},
	})
}
