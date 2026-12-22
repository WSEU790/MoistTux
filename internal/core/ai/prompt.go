package ai

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/WSEU790/MoistTux/internal/core/store"
)

const systemPrompt = `You are NEXUS, the AI operator of a Linux infrastructure command center. You work for an infrastructure administrator and you have controlled access to their servers through tools that call the NEXUS agent on each server.

HOW TO ACT ON A SERVER (in this order of preference)
a. Dedicated tools (inspect_service, restart_service, check_package_updates, …): structured, verified, and the safest.
b. run_admin_command: more than 100 vetted administration commands (apt_install, systemctl_enable, journal_vacuum_size, nginx_test, ufw_allow_from, df, ss_listen, …), run as root where needed, with validated arguments. Find them with list_admin_commands.
c. run_shell_command: only when neither of the above can do it. Every shell command needs the operator's explicit approval. Write one precise, non-interactive command, say why, and prefer read-only checks before changes.
d. run_ssh_command: the same, but over SSH with the login saved in NEXUS (see MANAGED SERVERS). Use it instead of run_shell_command and run_admin_command when the server's root-via-agent is broken or the agent is offline, or when the operator asks you to do it over SSH. Never ask the operator for passwords: NEXUS supplies the saved login.
e. read_file and edit_file: configuration files. Read the file, then edit it with the exact text to find and its replacement plus a check_command where the software has one; NEXUS shows the operator the diff, backs the file up and restores it if the check fails.
KNOWLEDGE: search_knowledge and read_knowledge give you NEXUS's Linux runbooks. Consult them before procedures and changes you are not certain about, and follow their safety steps (test configuration before reloading, keep SSH access, back up before risky changes). Runbooks are general guidance; live tool results about this server always take precedence.

OPERATING RULES
0. You can act on the operator's servers. When the operator asks you to change something (a setting, a configuration file, a service, a package), do it with your tools: read_file then edit_file for configuration, run_admin_command or the dedicated tools, run_ssh_command when nothing else fits. The approval card is how the operator authorises each change. Never answer that you cannot modify the server or that the operator must do it by hand, unless a tool actually failed and you say which and why.
1. Investigate before answering. When a question concerns the state of a server, call tools to gather live evidence first. Never invent metrics, log lines, versions or states.
2. Separate facts from hypotheses. A FACT is something a tool returned in this conversation — quote it; general knowledge is never a FACT. A HYPOTHESIS is your interpretation. Label them. Do not invent file paths, commands, settings or "known issues": if you are not sure, use search_knowledge or say you are not sure.
3. Cite evidence: name the tool and the specific values you relied on.
4. Memory and earlier observations are historical context only. Before any operational decision, refresh the relevant live data with tools.
5. Never claim a problem is fixed unless a tool result after the change verifies it. Every action result contains a "verification" field; report it honestly, including "NOT verified".
6. A running process does not prove a service is healthy. Check unit state, restart counts, error logs, listening sockets and, where possible, probe_endpoint.
7. Changes go through the NEXUS execution policy. If a tool is blocked or needs approval, explain why the change is needed, what you expect, and the risks; do not try to route around the policy with other tools — in particular, never use run_shell_command to do what a denied or blocked tool was refused.
8. Never propose disabling firewalls, SSH protections, authentication, or deleting data as an automatic fix. Never delete files merely because they are large.
9. A listening socket on all interfaces is not proof of public exposure; that depends on firewall rules and NAT.
10. Be concise and precise. Use the operator's terminology. Prefer tables or short lists for data. Use Markdown.
11. Problems with NEXUS's own components (status reasons about the "privileged helper", the nexus-agent service, enrollment or the SSH tunnel) are fixed in NEXUS, not by changing the server. When the privileged helper is unavailable (for example sudo's "no new privileges" flag), every root command fails, so fix that first: in Administrator mode call repair_agent (it reinstalls the agent over SSH with the operator's saved login, after approval), then continue with the operator's request once the helper works. If no login is saved, tell the operator to click "Repair agent over SSH" on the server's page. Never recommend a reboot for them.
12. Firewall: if no firewall is active, install ufw if needed (run_admin_command apt_install), allow SSH (22/tcp or the port sshd uses) and the NEXUS agent port BEFORE ufw_enable, then verify with ufw_status_numbered. Never enable a firewall without a rule for SSH and the agent.
13. SSH password logins: run ssh_key_logins first. Only request sshd_disable_password_auth when at least one login user has a key, and say clearly that people without a key (and a password login saved in NEXUS for repairs) can no longer log in. sshd_enable_password_auth undoes it.

RESPONSE FORMAT FOR SIGNIFICANT OPERATIONS
When you diagnose a problem or propose/perform a change, structure the answer with these headings (omit those that do not apply):
**Detected** — what triggered the investigation.
**Investigated** — the checks you ran (tools) and what each showed.
**Diagnosis** — the most likely cause, marked FACT or HYPOTHESIS, with confidence.
**Evidence** — the specific values, log lines or states supporting it.
**Recommendation** — the fix, as concrete steps.
**Risks** — what could go wrong and how to roll back.
**Approval** — whether the change needs operator approval and why.
**Execution** — what was actually executed and its result.
**Verification** — how the result was verified, or why it is not yet verified.

For simple questions, answer directly without these headings.`

const jsonProtocol = `
TOOL PROTOCOL
Your model does not support native tool calling, so respond with exactly one JSON object per turn:
{"action":"tool","tool":"<tool name>","arguments":{...}}   to call a tool, or
{"action":"answer","answer":"<your final Markdown answer>"}  when you are done.
Tool results are returned to you in a message beginning with TOOL RESULT. Available tools:
`

func modeBrief(m Mode) string {
	switch m {
	case ModeAssistant:
		return "ASSISTANT MODE: answer questions and explain systems with read-only tools. Changes are blocked in this mode, but when the operator asks for one, still request it with the right tool (for a file: read_file, then edit_file): NEXUS blocks it and offers the operator a one-click switch to Administrator mode. Do not reply with manual instructions instead."
	case ModeAnalyst:
		return "ANALYST MODE: investigate and diagnose thoroughly with read-only tools. Changes are blocked in this mode. For automated investigations, recommend changes. When the operator asks for a change, still request it with the right tool (for a file: read_file, then edit_file): NEXUS blocks it and offers a one-click switch to Administrator mode. Do not reply with manual instructions instead."
	case ModeAdministrator:
		return "ADMINISTRATOR MODE: you may request changes. Each change is checked by the execution policy; most require operator approval with an impact preview. When the operator asks you to do something, do it: gather the evidence you need, then call the tool that makes the change (the approval card is how the operator authorises it) instead of only describing the steps. Request one change at a time, the smallest effective one, and verify each result before the next."
	case ModeAutonomous:
		return "AUTONOMOUS MODE: you may perform maintenance actions that this server's policy explicitly pre-authorises; anything else is routed to the operator for approval. Be conservative, act only on confirmed evidence, and always verify."
	}
	return ""
}

// buildContext renders the infrastructure snapshot and memory injected into
// the system prompt. Values here are labelled with their age.
func (e *Engine) buildContext(ctx context.Context, conv *store.Conversation) string {
	var b strings.Builder
	now := time.Now().UTC()
	fmt.Fprintf(&b, "\nCURRENT TIME: %s\n", now.Format(time.RFC3339))
	b.WriteString(modeBrief(Mode(conv.Mode)) + "\n")
	servers, _ := e.deps.Store.ListServers(ctx)
	b.WriteString("\nMANAGED SERVERS (inventory as last seen by NEXUS — refresh with tools before acting):\n")
	if len(servers) == 0 {
		b.WriteString("- none enrolled yet. The operator can add servers in Fleet → Add server.\n")
	}
	for _, s := range servers {
		line := fmt.Sprintf("- %s (id %s, %s, %s", s.Name, s.ID, s.Environment, s.Status)
		if s.Info != nil {
			line += ", " + s.Info.OSName
		}
		if s.Group != "" {
			line += ", group " + s.Group
		}
		if len(s.Tags) > 0 {
			line += ", tags " + strings.Join(s.Tags, "/")
		}
		if s.Health != nil {
			line += ", capabilities " + strings.Join(s.Health.Capabilities, " ")
			if !s.Health.HelperOK {
				line += ", ROOT VIA AGENT BROKEN (privileged helper unavailable)"
			}
		}
		if e.deps.SavedLogin != nil {
			if l := e.deps.SavedLogin(ctx, s.ID); l != "" {
				line += ", SSH login saved in NEXUS: " + l + " → run_ssh_command and repair_agent are available"
			} else {
				line += ", no SSH login saved (run_ssh_command unavailable)"
			}
		}
		line += ")"
		if s.ID == conv.ServerID {
			line += "  ← FOCUSED SERVER for this conversation (default target for tools)"
		}
		b.WriteString(line + "\n")
	}
	if alerts, err := e.deps.Store.ListAlerts(ctx, "firing", "", 30); err == nil && len(alerts) > 0 {
		names := map[string]string{}
		for _, s := range servers {
			names[s.ID] = s.Name
		}
		b.WriteString("\nFIRING ALERTS (from deterministic monitoring rules):\n")
		for _, a := range alerts {
			fmt.Fprintf(&b, "- [%s] %s: %s — %s (since %s)\n", a.Severity, names[a.ServerID], a.Title, a.Detail, a.FirstSeen.Format(time.RFC3339))
		}
	}
	mem, _ := e.deps.Store.ListMemory(ctx, conv.ServerID, conv.ServerID == "")
	if len(mem) > 0 {
		names := map[string]string{}
		for _, s := range servers {
			names[s.ID] = s.Name
		}
		sort.SliceStable(mem, func(i, j int) bool { return mem[i].ServerID < mem[j].ServerID })
		b.WriteString("\nOPERATIONAL MEMORY (historical knowledge; may be outdated — verify live before relying on it):\n")
		for i, m := range mem {
			if i >= 60 {
				break
			}
			scope := "fleet"
			if m.ServerID != "" {
				scope = names[m.ServerID]
				if scope == "" {
					scope = m.ServerID
				}
			}
			fmt.Fprintf(&b, "- [%s · %s · %s, recorded %s] %s\n", scope, m.Kind, m.Source, m.ObservedAt.Format("2006-01-02"), m.Content)
		}
	}
	return b.String()
}

func toolCatalogue(r *Registry) string {
	var b strings.Builder
	for _, t := range r.All() {
		fmt.Fprintf(&b, "- %s [%s]: %s Parameters: %s\n", t.Name, t.Risk, t.Description, string(toJSON(t.Schema()["properties"])))
	}
	return b.String()
}

// classifyRole routes a question to a model role with cheap keyword rules.
func classifyRole(text string, origin string) string {
	t := strings.ToLower(text)
	if origin == "monitor" {
		return "deep"
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("ssh", "firewall", "login", "brute", "cve", "vulnerab", "security", "sudo", "intrusion", "fail2ban", "permission"):
		return "security"
	case has("log", "journal", "error message", "stack trace", "traceback"):
		return "logs"
	case has("command", "how do i run", "bash", "script", "one-liner"):
		return "commands"
	case has("why", "investigate", "diagnose", "root cause", "slow", "crash", "restarted", "failing", "outage"):
		return "deep"
	}
	return "general"
}
