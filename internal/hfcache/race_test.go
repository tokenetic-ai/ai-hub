package hfcache

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestDownloadStartReadsStatusUnderJobLock: Start read job.Status under dm.mu
// only, while the worker wrote it under job.mu (P1 #7). Run under -race.
func TestDownloadStartReadsStatusUnderJobLock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	oldAPI := hfAPIBase
	hfAPIBase = srv.URL
	defer func() { hfAPIBase = oldAPI }()

	dm := NewDownloadManager()
	job := &DownloadJob{Repo: "owner/name", Status: "downloading", cancel: func() {}}
	dm.active = job

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			job.finish("stopped", "stop")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = dm.Start("owner/name", "Q4_K_M")
		}
	}()
	wg.Wait()
}
