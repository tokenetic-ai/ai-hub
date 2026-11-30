package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/cloud"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// Main runs AI Hub with the process's arguments; it returns only after
// -version, -set-password, -backup or -restore, and exits on a fatal error.
func Main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.StringVar(&chatDBPath, "chat-db", "", "chat history and accounts database (default: chats.db next to the config file)")
	setPassword := flag.String("set-password", "", "set account `NAME`'s password, read from stdin (NAME becomes an admin if there's no such account), and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	backupTo := flag.String("backup", "", "back up the accounts, chats, settings and Docs to `FILE` (works while AI Hub runs) and exit")
	restoreFrom := flag.String("restore", "", "restore a backup `FILE` made by -backup or Settings (AI Hub must be stopped) and exit; the current files are kept, renamed")
	restoreCheck := flag.String("restore-check", "", "check that a backup `FILE` is whole and can be restored here, change nothing, and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(buildInfo.VersionLine())
		return
	}

	switch {
	case *backupTo != "":
		if err := runBackupCLI(*configPath, *backupTo, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	case *restoreCheck != "":
		if err := runRestoreCLI(*configPath, *restoreCheck, true, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	case *restoreFrom != "":
		if err := runRestoreCLI(*configPath, *restoreFrom, false, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	if *setPassword != "" {
		if err := auth.SetPasswordCLI(chatDBFile(*configPath), *setPassword, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	err := run(*configPath, sigCh, nil)
	if errors.Is(err, errRestart) {
		reexec()
	}
	if err != nil {
		log.Fatal(err)
	}
}

// errRestart is run's answer when an admin restarted AI Hub from Settings:
// everything has stopped and Main starts it again.
var errRestart = errors.New("restart")

// reexec starts AI Hub again in this process, with the same program,
// arguments and environment, so a service manager (systemd, launchd) sees
// the same process and nothing else needs to know.
func reexec() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("restart: finding this program: %v", err)
	}
	log.Printf("restarting %s", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		log.Fatalf("restart: %v", err)
	}
}

// httpShutdownGrace is how long in-flight requests get to finish on shutdown
// before their connections are closed.
var httpShutdownGrace = 5 * time.Second

// chatDBPath overrides where the chat history lives. It is a flag rather
// than a config.yaml key so neither the settings API nor a config import can
// point the server at a different file to write.
var chatDBPath string

func chatDBFile(configPath string) string {
	if chatDBPath != "" {
		return chatDBPath
	}
	return filepath.Join(filepath.Dir(configPath), "chats.db")
}

func openChats(configPath string, mgr *supervisor.Manager) (*chat.ChatService, *store.ChatStore, error) {
	path := chatDBFile(configPath)
	chatStore, err := store.OpenChatStore(path)
	if err != nil {
		log.Printf("chat history and accounts disabled, the page only says why: %v", err)
		return nil, nil, err
	}
	log.Printf("chat history: %s", path)
	return chat.NewChatService(chatStore, mgr), chatStore, nil
}

// run serves the manager until a signal arrives on stop. ready, if set, is
// called with the listening address once requests are being accepted.
func run(configPath string, stop chan os.Signal, ready func(addr string)) error {
	// A first start needs no hand-written config: make one for this machine.
	if made, bin, backend, err := config.WriteStarterConfig(configPath); err != nil {
		return fmt.Errorf("making a config at %s: %w", configPath, err)
	} else if made {
		if bin == "" {
			log.Printf("no config at %s: made one (gpu_backend %s); llama-server wasn't found, so install llama.cpp (macOS: brew install llama.cpp) or set server_bin there", configPath, backend)
		} else {
			log.Printf("no config at %s: made one (llama-server %s, gpu_backend %s); add models in the web UI", configPath, bin, backend)
		}
	}
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	log.Printf("loaded %d instance(s) from %s", len(cfg.Instances), configPath)
	for _, w := range cfg.RemovedFlagWarnings() {
		log.Printf("WARNING: %s; llama-server refuses it and the instance won't start until it's replaced", w)
	}

	// Bind before starting anything: if the port is taken we must fail before
	// any llama-server is spawned, or those children would outlive us.
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.ManagerPort))
	if err != nil {
		return fmt.Errorf("listening on port %d: %w", cfg.ManagerPort, err)
	}

	hfcache.SweepIncomplete()
	mgr := supervisor.NewManager(cfg)

	// Secrets (Settings, System, Secrets) before anything reads them: the web search
	// key and MCP servers' ${NAME}.
	secrets, err := config.LoadSecrets(configPath)
	if err != nil {
		log.Printf("secrets: %v (only the environment is used)", err)
	} else {
		config.UseSecrets(secrets)
	}
	ws := NewWebServer(mgr, cfg, hfcache.NewDownloadManager())
	ws.secrets = secrets
	restartCh := make(chan struct{}, 1)
	ws.restart = func() {
		select {
		case restartCh <- struct{}{}:
		default:
		}
	}
	chats, chatStore, dbErr := openChats(configPath, mgr)
	ws.Chats = chats
	if chatStore != nil {
		ws.users = auth.NewUserStore(chatStore.Db)
		mgr.Events.Attach(chatStore.Db)
		mgr.Stats.Attach(chatStore.Db)
		mgr.Vram.Attach(chatStore.Db)
		ws.Cfg.Mu.RLock()
		docsConf := ws.Cfg.Docs
		ws.Cfg.Mu.RUnlock()
		if ws.docs, err = docs.NewDocService(docsConf, chatStore, ws.Tika); err != nil {
			log.Printf("docs disabled: %v", err)
		}
		ws.Cfg.Mu.RLock()
		cloudConf := ws.Cfg.Cloud
		ws.Cfg.Mu.RUnlock()
		if ws.cloud = cloud.New(cloudConf, chatStore); ws.cloud != nil {
			ws.cloud.Event = func(msg string) { mgr.Events.Add(supervisor.EvConfig, "", msg) }
		}
		if ws.users.Enabled() {
			log.Printf("accounts: signing in is required")
		} else {
			log.Printf("accounts: none yet: open AI Hub in a browser and create the admin account (until then nothing else works)")
		}
	} else {
		ws.authErr = dbErr
	}
	// After model_runs is loaded, so the boot's fit warnings know the
	// instances' measured VRAM.
	mgr.OnReady = ws.onInstanceReady
	mgr.StartAll()
	mgr.Sched.StartIdleLoop()
	mgr.Sched.PreloadAtBoot()
	mgr.Ram.Start()
	mgr.Events.Add(supervisor.EvManager, "", "AI Hub started")
	if chats != nil {
		chats.Reader = ws.reader
		chats.Images = ws.ImageGen
		if ws.docs != nil {
			// First, so a long list of MCP tools never crowds them out.
			chats.Tools.Add(docs.DocsToolSource{D: ws.docs})
		}
		ws.attachWebTools(chats)
		ws.attachMCPTools(chats)
		if ws.docs != nil {
			chats.Docs = ws.docs
			ws.docs.UseModels(ws.docModels)
			ws.docs.UseChat(mgr)
			ws.docs.Start()
			log.Printf("docs: projects' files in %s, search index %s", ws.docs.Dir, rag.RagPath(ws.docs.Store.Path))
		}
	}
	apiCtx, stopAPI := context.WithCancel(context.Background())
	defer stopAPI()
	ws.StartAPIState(apiCtx)
	ws.startDashboard(apiCtx)
	ws.startUpdateCheck(apiCtx)
	ws.startBackupSchedule(apiCtx)
	ws.mcp.Boot()
	if ws.reader != nil {
		log.Printf("images: described by %s (%s) for models that can't see", config.ReaderName, ws.reader.Model)
	}
	if p := ws.enhancer; p != nil {
		log.Printf("images: prompts enhanced by %s (%s)", p.Name, p.Model)
	}
	if g := ws.ImageGen; g != nil {
		for _, e := range g.Models {
			log.Printf("images: %s runs %s on GPU %v", e.Name, e.Preset.Label, e.GPUIDs)
		}
		g.Boot()
	}
	if s := ws.Speech; s != nil {
		for _, e := range s.Models {
			log.Printf("speech: %s runs %s (%s) on GPU %v", e.Name, e.Preset.Label, e.Preset.Engine, e.GPUIDs)
		}
		s.Boot()
	}
	if dm := ws.docModels; dm != nil {
		for _, e := range dm.Models {
			log.Printf("docs: %s runs %s on GPU %d", e.Name, e.Preset.Label, e.GPU)
		}
		dm.Boot()
	}
	if t := ws.Tika; t != nil {
		go func() {
			if st := t.ProbeNow(); st.OK {
				log.Printf("documents: read by %s at %s", st.Version, t.Shown)
			} else {
				log.Printf("documents: Tika at %s isn't answering (%s); the browser reads documents until it does", t.Shown, st.Err)
			}
		}()
	}
	closeChats := func() {
		stopAPI()
		ws.checks.cancel()
		ws.mcp.Close()
		ws.crawl.Close() // the browsers and their proxy
		if ws.docs != nil {
			ws.docs.Close()
		}
		if chats != nil {
			chats.Shutdown(5 * time.Second)
			ws.Usage.Close()
			mgr.Events.Add(supervisor.EvManager, "", "AI Hub stopped")
			mgr.Stats.Close()
			mgr.Events.Close()
			mgr.Vram.Detach()
			chatStore.Close()
		}
		if ws.ImageGen != nil {
			ws.ImageGen.Close()
		}
		if ws.Speech != nil {
			ws.Speech.Close()
		}
		ws.docModels.Close()
	}
	// What a restart would change is measured from here, once start-up is done.
	ws.bootSections = cfg.SectionsSig()
	srv := &http.Server{Handler: ws}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	log.Printf("web UI available at http://localhost:%d", cfg.ManagerPort)
	if ready != nil {
		ready(ln.Addr().String())
	}
	// Funnel starts once requests are being accepted, and stops before
	// anything else, so the internet never reaches a half-started or
	// half-stopped manager.
	if ws.funnel != nil {
		log.Printf("internet: /v1 through Tailscale Funnel on port %d (Settings, Network and internet)", ws.funnel.Port)
		ws.funnel.Start()
	}

	restarting := false
	select {
	case sig := <-stop:
		// Restore default signal handling so a second Ctrl-C/SIGTERM kills us
		// even if a llama-server refuses to die.
		signal.Stop(stop)
		log.Printf("received %v, shutting down (signal again to force exit)", sig)
	case <-restartCh:
		restarting = true
		log.Printf("restarting to apply Settings")
	case err := <-serveErr:
		ws.funnel.Close()
		closeChats()
		mgr.Shutdown()
		return fmt.Errorf("http server: %w", err)
	}
	ws.funnel.Close()

	// Stop taking requests first, so nothing can start an instance while the
	// manager is stopping them.
	ctx, cancel := context.WithTimeout(context.Background(), httpShutdownGrace)
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
	cancel()
	closeChats()
	mgr.Shutdown()
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	if restarting {
		return errRestart
	}
	return nil
}
