package app

// The services AI Hub can use but doesn't contain, Apache Tika and SearXNG,
// started and stopped from Settings with Docker: GET /api/services, POST
// /api/services/{name}/start and /stop (admins only, by gate). AI Hub writes
// its embedded deploy/ files next to its config, runs docker compose, waits
// for the service to answer and turns the feature on at its address on this
// machine; it applies after Restart AI Hub, like every Settings section.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/deploy"
	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// dockerService is one service in deploy/docker-compose.yml.
type dockerService struct {
	Label     string
	Container string // its container_name
	URL       string // where it answers on this machine
	// enable turns the feature on at url, keeping the rest of its section.
	enable func(cfg *config.Config, url string) (section string, value any)
}

var dockerServices = map[string]*dockerService{
	"tika": {Label: "Apache Tika", Container: "ai-hub-tika", URL: "http://127.0.0.1:9998",
		enable: func(cfg *config.Config, url string) (string, any) {
			t := cfg.Sections()["tika"].(config.TikaConf)
			t.Enabled, t.URL = true, url
			return "tika", t
		}},
	"searxng": {Label: "SearXNG", Container: "ai-hub-searxng", URL: config.DefaultSearXNGURL,
		enable: func(cfg *config.Config, url string) (string, any) {
			w := cfg.Sections()["web_tools"].(config.WebToolsConf)
			w.Search.Enabled, w.Search.URL = true, url
			return "web_tools", w
		}},
}

const (
	// dockerUpTimeout covers the first start, which downloads the image
	// (about 1 GB for Tika with OCR).
	dockerUpTimeout     = 30 * time.Minute
	dockerQuickTimeout  = 30 * time.Second
	serviceReadyTimeout = 2 * time.Minute
	searxngSecretName   = "SEARXNG_SECRET"
)

// serviceJob is a start or stop in progress, or the last one.
type serviceJob struct {
	Action  string `json:"action"` // start or stop
	Running bool   `json:"running"`
	Step    string `json:"step,omitempty"`
	Output  string `json:"output,omitempty"` // the last lines docker printed
	Error   string `json:"error,omitempty"`
	Done    int64  `json:"done,omitempty"`
}

type serviceJobs struct {
	mu   sync.Mutex
	jobs map[string]*serviceJob
}

func (j *serviceJobs) get(name string) *serviceJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.jobs == nil {
		return nil
	}
	if job := j.jobs[name]; job != nil {
		c := *job
		return &c
	}
	return nil
}

// begin records a new job unless one is running.
func (j *serviceJobs) begin(name, action string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.jobs == nil {
		j.jobs = map[string]*serviceJob{}
	}
	if job := j.jobs[name]; job != nil && job.Running {
		return false
	}
	j.jobs[name] = &serviceJob{Action: action, Running: true, Step: "Starting"}
	return true
}

func (j *serviceJobs) update(name string, f func(*serviceJob)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job := j.jobs[name]; job != nil {
		f(job)
	}
}

// servicesDir is where AI Hub keeps its copy of deploy/: next to its config.
func (ws *WebServer) servicesDir() string {
	return filepath.Join(filepath.Dir(ws.Cfg.Path), "services")
}

// writeServiceFiles writes the embedded compose file (always: it is AI
// Hub's) and SearXNG's settings.yml (only if missing: the admin may edit it).
func (ws *WebServer) writeServiceFiles() (string, error) {
	dir := ws.servicesDir()
	if err := os.MkdirAll(filepath.Join(dir, "searxng"), 0o755); err != nil {
		return "", err
	}
	compose, err := fs.ReadFile(deploy.Files, "docker-compose.yml")
	if err != nil {
		return "", err
	}
	if err := config.WriteFileAtomic(filepath.Join(dir, "docker-compose.yml"), compose); err != nil {
		return "", err
	}
	settings := filepath.Join(dir, "searxng", "settings.yml")
	if _, err := os.Stat(settings); errors.Is(err, fs.ErrNotExist) {
		b, err := fs.ReadFile(deploy.Files, "searxng/settings.yml")
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(settings, b, 0o644); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// dockerEnv is the environment docker compose runs with: AI Hub's, the
// folder docker is in on PATH (its credential helpers live there), and
// SearXNG's secret, made once and kept with the other secrets.
func (ws *WebServer) dockerEnv(docker string) ([]string, error) {
	env := os.Environ()
	env = append(env, "PATH="+filepath.Dir(docker)+string(os.PathListSeparator)+os.Getenv("PATH"))
	secret, ok := "", false
	if ws.secrets != nil {
		secret, ok = ws.secrets.Get(searxngSecretName)
	}
	if !ok || secret == "" {
		secret, ok = config.LookupSecret(searxngSecretName) // or AI Hub's environment
	}
	if !ok || secret == "" {
		if ws.secrets == nil {
			return nil, errors.New("secrets are unavailable, so SearXNG can't get its secret (see AI Hub's log)")
		}
		secret = randomHex(32)
		if err := ws.secrets.Set(searxngSecretName, secret); err != nil {
			return nil, err
		}
	}
	return append(env, searxngSecretName+"="+secret), nil
}

// dockerError turns docker's complaints into what to do about them.
func dockerError(out string, err error) string {
	o := strings.ToLower(out)
	switch {
	case strings.Contains(o, "cannot connect to the docker daemon") || strings.Contains(o, "is the docker daemon running") || strings.Contains(o, "docker desktop is not running"):
		return "Docker isn't running: open Docker Desktop (Mac) or start the docker service (Linux), then try again"
	case strings.Contains(o, "permission denied") && strings.Contains(o, "docker.sock"):
		return "AI Hub's user may not use Docker: on Linux, add it to the docker group (sudo usermod -aG docker <user>) and restart AI Hub"
	case strings.Contains(o, "port is already allocated") || strings.Contains(o, "address already in use"):
		return "the port is taken by another program; stop it, or run the service yourself and set its address here"
	case strings.Contains(o, "docker: 'compose' is not a docker command") || strings.Contains(o, "unknown command \"compose\""):
		return "this Docker has no compose plugin; install Docker Compose v2"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Docker took too long"
	}
	if last := lastLines(out, 1); last != "" {
		return last
	}
	return err.Error()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// runDocker runs docker with args and returns what it printed.
func runDocker(ctx context.Context, docker string, env []string, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, docker, args...)
	cmd.Env, cmd.Dir = env, dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return out.String(), err
}

// containerState is a service's container: running, exited, created...,
// "missing" when there is none, or "" when Docker couldn't say.
func containerState(ctx context.Context, docker string, env []string, s *dockerService) (string, string) {
	out, err := runDocker(ctx, docker, env, "", "inspect", "--format", "{{.State.Status}}", s.Container)
	if err != nil {
		if strings.Contains(strings.ToLower(out), "no such object") || strings.Contains(strings.ToLower(out), "no such container") {
			return "missing", ""
		}
		return "", dockerError(out, err)
	}
	return strings.TrimSpace(out), ""
}

// waitAnswering waits until url answers HTTP at all (any status below 500).
func waitAnswering(ctx context.Context, url string) error {
	client := &http.Client{Timeout: 5 * time.Second}
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("it doesn't answer at %s yet; look at docker logs", url)
		case <-time.After(time.Second):
		}
	}
}

type serviceStatus struct {
	Label string      `json:"label"`
	URL   string      `json:"url"`
	State string      `json:"state,omitempty"` // running, exited, missing, ...
	Job   *serviceJob `json:"job,omitempty"`
}

// handleServices is GET /api/services: whether Docker is there and what
// each service's container is doing.
func (ws *WebServer) handleServices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	docker := config.DetectProgram("docker")
	out := map[string]any{"docker": docker != ""}
	svcs := map[string]serviceStatus{}
	var dockerErr string
	for name, s := range dockerServices {
		st := serviceStatus{Label: s.Label, URL: s.URL, Job: ws.serviceJobs.get(name)}
		if docker != "" && dockerErr == "" {
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			st.State, dockerErr = containerState(ctx, docker, os.Environ(), s)
			cancel()
		}
		svcs[name] = st
	}
	out["services"] = svcs
	if dockerErr != "" {
		out["docker_error"] = dockerErr
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleService is POST /api/services/{name}/start or /stop. Both run in
// the background; GET /api/services follows them.
func (ws *WebServer) handleService(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/services/"), "/")
	s := dockerServices[name]
	if s == nil || (action != "start" && action != "stop") {
		http.NotFound(w, r)
		return
	}
	docker := config.DetectProgram("docker")
	if docker == "" {
		http.Error(w, "Docker isn't installed on this machine: install Docker Desktop (Mac) or Docker Engine (Linux), or run "+s.Label+" yourself and set its address here", http.StatusConflict)
		return
	}
	if !ws.serviceJobs.begin(name, action) {
		http.Error(w, s.Label+" is already being started or stopped", http.StatusConflict)
		return
	}
	who := auth.UserOf(r).Name
	go ws.runServiceJob(name, s, action, docker, who)
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"job": ws.serviceJobs.get(name)})
}

func (ws *WebServer) runServiceJob(name string, s *dockerService, action, docker, who string) {
	fail := func(msg string) {
		ws.serviceJobs.update(name, func(j *serviceJob) { j.Running, j.Error, j.Done = false, msg, time.Now().UnixMilli() })
		log.Printf("services: %s %s failed: %s", action, name, msg)
	}
	step := func(text string) { ws.serviceJobs.update(name, func(j *serviceJob) { j.Step = text }) }
	dir, err := ws.writeServiceFiles()
	if err != nil {
		fail("writing the Docker files: " + err.Error())
		return
	}
	env, err := ws.dockerEnv(docker)
	if err != nil {
		fail(err.Error())
		return
	}
	compose := []string{"compose", "-f", filepath.Join(dir, "docker-compose.yml"), "-p", "ai-hub"}
	if action == "stop" {
		ctx, cancel := context.WithTimeout(context.Background(), dockerQuickTimeout+30*time.Second)
		defer cancel()
		step("Stopping " + s.Label)
		if out, err := runDocker(ctx, docker, env, dir, append(compose, "stop", name)...); err != nil {
			fail(dockerError(out, err))
			return
		}
		ws.serviceJobs.update(name, func(j *serviceJob) { j.Running, j.Step, j.Done = false, "Stopped", time.Now().UnixMilli() })
		ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("%s stopped in Docker%s", s.Label, by(who)))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerUpTimeout)
	defer cancel()
	step("Downloading and starting " + s.Label + " (the first time can take a few minutes)")
	out, err := runDocker(ctx, docker, env, dir, append(compose, "up", "-d", name)...)
	ws.serviceJobs.update(name, func(j *serviceJob) { j.Output = lastLines(out, 12) })
	if err != nil {
		fail(dockerError(out, err))
		return
	}
	step("Waiting for " + s.Label + " to answer")
	rctx, rcancel := context.WithTimeout(context.Background(), serviceReadyTimeout)
	err = waitAnswering(rctx, s.URL)
	rcancel()
	if err != nil {
		fail(err.Error())
		return
	}
	section, value := s.enable(ws.Cfg, s.URL)
	raw, _ := json.Marshal(value)
	if _, err := ws.Cfg.SetSection(section, raw, false); err != nil {
		fail(s.Label + " runs, but turning it on failed: " + err.Error())
		return
	}
	ws.serviceJobs.update(name, func(j *serviceJob) {
		j.Running, j.Step, j.Done = false, "Turned on. Restart AI Hub to use it.", time.Now().UnixMilli()
	})
	ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("%s started in Docker%s and turned on (applies after a restart)", s.Label, by(who)))
}

func by(who string) string {
	if who == "" {
		return ""
	}
	return " by " + who
}
