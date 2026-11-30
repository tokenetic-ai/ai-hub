package app

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestRestoreRefusesWhileRunning: -restore won't swap files under a running
// AI Hub (something answers on the config's port).
func TestRestoreRefusesWhileRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	conf := filepath.Join(dir, "config.yaml")
	os.WriteFile(conf, []byte("manager_port: "+port+"\n"), 0o600)
	var out bytes.Buffer
	err := runRestoreCLI(conf, filepath.Join(dir, "missing.tar.gz"), false, &out)
	if err == nil || !strings.Contains(err.Error(), "AI Hub is running") || !strings.Contains(err.Error(), port) {
		t.Errorf("err = %v", err)
	}
	if p, up := hubAnswering(conf); !up || strconv.Itoa(p) != port {
		t.Errorf("hubAnswering = %d %v", p, up)
	}
	srv.Close()
	if _, up := hubAnswering(conf); up {
		t.Error("nothing listens now, but it says AI Hub is running")
	}
}
