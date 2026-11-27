package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestRemovedFlagsRefusedByTheEditorAndImport(t *testing.T) {
	ws, _ := newTestServer(t)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		ws.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodPost, "/api/config/instances", `{"name":"n","model":"/m.gguf","port":9050,"gpu_ids":[0],"extra_args":["--no-mmap"]}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "removed in llama.cpp b10875") {
		t.Errorf("add: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, "/api/config/instances", `{"name":"a","model":"/m.gguf","port":9051,"gpu_ids":[0],"load_mode":"none"}`); rec.Code != http.StatusOK {
		t.Fatalf("add a: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPut, "/api/config/instances/a", `{"name":"a","model":"/m.gguf","port":9051,"gpu_ids":[0],"extra_args":["--mlock"]}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "--mlock was removed") {
		t.Errorf("edit: %d %s", rec.Code, rec.Body)
	}
	// An edit that doesn't send load_mode keeps it.
	if rec := do(http.MethodPut, "/api/config/instances/a", `{"name":"a","model":"/m.gguf","port":9052,"gpu_ids":[0]}`); rec.Code != http.StatusOK {
		t.Fatalf("edit a: %d %s", rec.Code, rec.Body)
	}
	if got := ws.Cfg.GetInstances()[0].LoadMode; got != "none" {
		t.Errorf("load_mode after an edit without it: %q", got)
	}
	body, ct := multipartConfigBody(t, "server_bin: /bin/true\nextra_args: [--direct-io]\n")
	req := httptest.NewRequest(http.MethodPost, "/api/config/import", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	ws.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "--direct-io was removed") {
		t.Errorf("import: %d %s", rec.Code, rec.Body)
	}
	var st []supervisor.InstanceStatus
	rec = do(http.MethodGet, "/api/instances", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || len(st) != 1 || len(st[0].Warnings) != 0 {
		t.Errorf("instances: %s", rec.Body)
	}
}
