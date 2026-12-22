// Package app wires the NEXUS core subsystems together.
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/WSEU790/MoistTux/internal/core/agentupdate"
	"github.com/WSEU790/MoistTux/internal/core/forecast"
	"github.com/WSEU790/MoistTux/internal/core/sitecheck"
	"github.com/WSEU790/MoistTux/internal/protocol"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/WSEU790/MoistTux/internal/core/ai"
	"github.com/WSEU790/MoistTux/internal/core/api"
	"github.com/WSEU790/MoistTux/internal/core/chatgpt"
	"github.com/WSEU790/MoistTux/internal/core/deploy"
	"github.com/WSEU790/MoistTux/internal/core/events"
	"github.com/WSEU790/MoistTux/internal/core/fleet"
	"github.com/WSEU790/MoistTux/internal/core/identity"
	"github.com/WSEU790/MoistTux/internal/core/knowledge"
	"github.com/WSEU790/MoistTux/internal/core/monitor"
	"github.com/WSEU790/MoistTux/internal/core/notify"
	"github.com/WSEU790/MoistTux/internal/core/secrets"
	"github.com/WSEU790/MoistTux/internal/core/store"
	"github.com/WSEU790/MoistTux/internal/core/tunnel"
	"github.com/WSEU790/MoistTux/internal/core/update"
	"github.com/WSEU790/MoistTux/internal/core/webui"
)

// ErrUpdating is returned by Start when a verified update installer was
// launched instead of starting the core; the caller should exit.
var ErrUpdating = errors.New("installing a downloaded NEXUS update")

// Version is set at build time.
var Version = "0.1.0-dev"

type Options struct {
	DataDir   string
	Listen    string // default 127.0.0.1:0 (random free port)
	DevOrigin string
	LogOutput io.Writer
	// Quit closes the desktop app (set by the Windows shell). When nil, the
	// app cannot restart itself to apply an update.
	Quit func()
	// InstallOnStart lets the shell apply a downloaded update before the core starts.
	InstallOnStart bool
}

type App struct {
	Store     *store.Store
	Bus       *events.Bus
	Fleet     *fleet.Manager
	Monitor   *monitor.Engine
	Notifier  *notify.Notifier
	Deploy    *deploy.Manager
	Update    *update.Updater
	AI        *ai.Engine
	Knowledge *knowledge.Library
	Agents    *agentupdate.Manager
	ChatGPT   *chatgpt.Manager
	Sites     *sitecheck.Runner
	Forecast  *forecast.Engine
	API       *api.Server
	opts      Options
	Log       *log.Logger

	URL    string // launch URL including the one-time token
	Addr   string
	Token  string
	srv    *http.Server
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
	idMu   sync.RWMutex
	ident  *identity.Identity
}

// DefaultDataDir returns %LOCALAPPDATA%\NEXUS on Windows and the XDG data
// directory elsewhere.
func DefaultDataDir() string {
	if runtime.GOOS == "windows" {
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "NEXUS")
		}
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "nexus")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "nexus")
}

func Start(ctx context.Context, opts Options) (*App, error) {
	if opts.DataDir == "" {
		opts.DataDir = DefaultDataDir()
	}
	if opts.Listen == "" {
		opts.Listen = "127.0.0.1:0"
	}
	if opts.LogOutput == nil {
		opts.LogOutput = os.Stderr
	}
	if host, _, err := net.SplitHostPort(opts.Listen); err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
		return nil, errors.New("the NEXUS console only listens on the loopback interface")
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(opts.DataDir, "nexus.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	logger := log.New(io.MultiWriter(opts.LogOutput, logFile), "nexus ", log.LstdFlags|log.LUTC)

	prot, err := secrets.Default(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("secret store: %w", err)
	}
	st, err := store.Open(filepath.Join(opts.DataDir, "nexus.db"))
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	host, _ := os.Hostname()
	id, err := identity.LoadOrCreate(opts.DataDir, prot, host)
	if err != nil {
		st.Close()
		return nil, err
	}
	a := &App{Store: st, Bus: events.New(), Log: logger, ident: id, opts: opts}
	upSettings := update.DefaultSettings()
	_, _ = st.GetSetting(ctx, "update.settings", &upSettings)
	if opts.InstallOnStart && upSettings.AutoInstall {
		if p, err := update.TakePending(opts.DataDir, Version); err == nil {
			if err := update.Launch(p); err == nil {
				_ = st.Audit(ctx, "nexus", "update.install", p.Version, map[string]string{"from": Version, "trigger": "start"})
				logger.Printf("installing update %s", p.Version)
				st.Close()
				return nil, ErrUpdating
			} else {
				logger.Printf("update %s could not be launched: %v", p.Version, err)
			}
		}
	}
	a.Update = update.New(Version, opts.DataDir, logger, func(s update.Status) { a.Bus.Publish("update", s) })
	a.Update.SetSettings(upSettings)
	identFn := func() *identity.Identity { a.idMu.RLock(); defer a.idMu.RUnlock(); return a.ident }

	if n, err := st.RecoverInterrupted(ctx); err == nil && n > 0 {
		logger.Printf("marked %d interrupted executions as failed (outcome unknown)", n)
		_ = st.Audit(ctx, "nexus", "recovery.interrupted_executions", "executions", map[string]int64{"count": n})
	}

	a.Fleet = fleet.New(st, a.Bus, identFn, fleet.DefaultConfig(), logger)
	a.Notifier = notify.New(st, a.Bus, prot, logger)
	a.Monitor = monitor.New(st, a.Bus, a.Notifier, monitor.DefaultConfig(), logger)
	api.LoadMonitoringSettings(st, a.Monitor, a.Fleet)
	reg := ai.BuildRegistry()
	pol := &ai.PolicyStore{}
	*pol = ai.NewPolicyStore(st)
	lib, err := knowledge.Load()
	if err != nil {
		return nil, fmt.Errorf("knowledge library: %w", err)
	}
	a.Knowledge = lib
	a.ChatGPT = chatgpt.New(st, prot, logger)
	a.ChatGPT.OnChange = func() { a.Bus.Publish("ai.chatgpt", a.ChatGPT.Status()) }
	deps := &ai.Deps{Store: st, Fleet: a.Fleet, Bus: a.Bus, Log: logger, Registry: reg, Policies: pol, Knowledge: lib, Protector: prot, ChatGPT: a.ChatGPT}
	a.AI = ai.NewEngine(deps)
	a.Monitor.SetInvestigator(func(ctx context.Context, inc *store.Incident) {
		p, _ := pol.Effective(ctx, inc.ServerID)
		if p.MonitoringLevel == "read_only" {
			return
		}
		a.AI.Investigate(ctx, inc)
	})
	a.Fleet.SetDialers(tunnel.NewManager(st, prot, logger))
	a.Agents = agentupdate.New(a.Fleet, st, a.Bus, logger, Version)
	a.Sites = sitecheck.New(st, a.Monitor, a.Bus, logger)
	deps.Sites = a.Sites
	a.Deploy = deploy.NewManager(a.Fleet, st, a.Bus, prot, logger)
	deps.SavedLogin = a.Deploy.SavedLabel
	deps.SSHExec = func(ctx context.Context, serverID, command string, root bool, timeout time.Duration) (string, string, int, error) {
		res, err := a.Deploy.RunSSH(ctx, serverID, command, root, timeout)
		if res == nil {
			return "", "", -1, err
		}
		return res.Stdout, res.Stderr, res.ExitCode, err
	}
	deps.RunSSH = func(ctx context.Context, serverID, command string, root bool, timeout time.Duration) (map[string]any, error) {
		res, err := a.Deploy.RunSSH(ctx, serverID, command, root, timeout)
		if res == nil {
			return nil, err
		}
		trim := func(s string, n int) string {
			if len(s) <= n {
				return s
			}
			return s[:n/3] + "\n… [" + fmt.Sprint(len(s)-n) + " characters omitted] …\n" + s[len(s)-2*n/3:]
		}
		out := map[string]any{"via": "ssh", "login": res.User + "@" + res.Host, "privilege": res.Privilege, "exit_code": res.ExitCode,
			"duration_ms": res.DurationMS, "stdout": trim(res.Stdout, 6000), "stderr": trim(res.Stderr, 2000), "status": "succeeded"}
		if res.ExitCode != 0 {
			out["status"] = "failed"
		}
		return out, err
	}
	deps.HasSavedLogin = func(ctx context.Context, serverID string) bool {
		c, err := a.Deploy.Saved(ctx, serverID)
		return err == nil && c != nil
	}
	// The AI's repair_agent tool: an SSH upgrade with the saved login, run
	// only after the operator approved it. The login stays sealed in NEXUS.
	deps.RepairAgent = func(ctx context.Context, serverID string) (map[string]any, error) {
		j, err := a.Deploy.Start(deploy.Request{Mode: "upgrade", ServerID: serverID, UseSaved: true})
		if err != nil {
			return nil, err
		}
		for {
			cur, ok := a.Deploy.Get(j.ID)
			if !ok {
				return nil, errors.New("the repair job disappeared")
			}
			if cur.State != "running" {
				steps := []string{}
				for _, st := range cur.Steps {
					steps = append(steps, st.Label+": "+st.Status+" "+st.Detail)
				}
				out := map[string]any{"state": cur.State, "steps": steps}
				if cur.State != "succeeded" {
					return out, fmt.Errorf("repair failed: %s %s", cur.Error, cur.Hint)
				}
				out["note"] = "the agent was reinstalled with the current service file; root commands work again once its health check reports the helper as available (within a few seconds)"
				return out, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	a.Forecast = forecast.New(st, a.Monitor)
	deps.Forecast = a.Forecast
	onSamples := func(srv *store.Server, s []protocol.MetricsSample) {
		a.Monitor.OnSamples(srv, s)
		a.Forecast.OnSamples(srv, s)
	}
	a.Fleet.SetHooks(fleet.Hooks{OnSamples: onSamples, OnInventory: a.Monitor.OnInventory, OnStatus: a.Monitor.OnStatus, OnReboot: a.Monitor.OnReboot})

	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	a.Token = hex.EncodeToString(tok)
	a.API = &api.Server{Store: st, Bus: a.Bus, Fleet: a.Fleet, Monitor: a.Monitor, Notifier: a.Notifier, Deploy: a.Deploy, Update: a.Update, ApplyUpdate: a.ApplyUpdate, AI: a.AI, Registry: reg, Policies: pol, Knowledge: lib, Agents: a.Agents, ChatGPT: a.ChatGPT, Sites: a.Sites, Forecast: a.Forecast,
		Identity: identFn, Log: logger, UI: webui.FS(), Token: a.Token, Version: Version, DataDir: opts.DataDir, Started: time.Now().UTC(), DevOrigin: opts.DevOrigin}

	ln, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return nil, err
	}
	a.ln = ln
	a.Addr = ln.Addr().String()
	a.API.SetListenAddr(a.Addr)
	a.URL = "http://" + a.Addr + "/?token=" + a.Token

	cctx, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	if err := a.Fleet.Start(cctx); err != nil {
		cancel()
		return nil, err
	}
	a.srv = &http.Server{Handler: a.API.Handler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	a.wg.Add(3)
	go func() { defer a.wg.Done(); _ = a.srv.Serve(ln) }()
	go func() { defer a.wg.Done(); a.maintenance(cctx) }()
	go func() { defer a.wg.Done(); a.Update.Run(cctx, 45*time.Second, 6*time.Hour) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.Agents.Run(cctx, time.Hour) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.Sites.Run(cctx) }()
	_ = st.Audit(ctx, "nexus", "core.start", host, map[string]string{"version": Version, "fingerprint": id.Fingerprint})
	logger.Printf("NEXUS %s ready on http://%s (data %s)", Version, a.Addr, opts.DataDir)
	return a, nil
}

func (a *App) maintenance(ctx context.Context) {
	fast := time.NewTicker(30 * time.Second)
	slow := time.NewTicker(5 * time.Minute)
	defer fast.Stop()
	defer slow.Stop()
	_ = a.Store.Rollup(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-fast.C:
			a.AI.ExpireApprovals(ctx)
			a.Monitor.Sweep(ctx)
		case <-slow.C:
			if err := a.Store.Rollup(ctx); err != nil {
				a.Log.Printf("telemetry rollup: %v", err)
			}
		}
	}
}

func (a *App) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.srv.Shutdown(ctx)
	a.cancel()
	a.wg.Wait()
	return a.Store.Close()
}

// ApplyUpdate launches the downloaded installer and closes the app so it can
// be replaced; the installer starts NEXUS again when it is done.
func (a *App) ApplyUpdate() error {
	if a.opts.Quit == nil {
		return errors.New("this NEXUS process cannot restart itself; download the new release from GitHub")
	}
	p, err := update.TakePending(a.opts.DataDir, Version)
	if err != nil {
		return fmt.Errorf("no verified update is ready: %w", err)
	}
	if err := update.Launch(p); err != nil {
		return err
	}
	_ = a.Store.Audit(context.Background(), "operator", "update.install", p.Version, map[string]string{"from": Version, "trigger": "restart"})
	go func() {
		time.Sleep(400 * time.Millisecond) // let the HTTP response reach the UI
		a.opts.Quit()
	}()
	return nil
}
