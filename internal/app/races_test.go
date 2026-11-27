package app

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
)

// TestParallelSetupMakesOneAdmin: setup pages sent at once make one admin,
// not one each.
func TestParallelSetupMakesOneAdmin(t *testing.T) {
	rig := newUsersRig(t)
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 20 {
		b := rig.browser(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			code, _ := b.do("POST", "/api/users", map[string]string{"name": fmt.Sprintf("root%d", i), "password": "root-password", "role": auth.AccountAdmin})
			mu.Lock()
			codes[code]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	list, _ := rig.ws.users.List()
	if codes[http.StatusCreated] != 1 || len(list) != 1 {
		t.Fatalf("answers %v, accounts %d", codes, len(list))
	}
}

// TestParallelWrongPasswordsHitTheLimit: wrong passwords sent all at once
// get no more tries than the limit, and then the right one is blocked too.
func TestParallelWrongPasswordsHitTheLimit(t *testing.T) {
	rig := newUsersRig(t)
	withAdminAndUser(t, rig)
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 40 {
		b := rig.browser(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			code, _ := b.do("POST", "/api/auth/login", map[string]string{"name": "bob", "password": "wrong-password"})
			mu.Lock()
			codes[code]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if codes[http.StatusUnauthorized] > auth.LoginFailLimit || codes[http.StatusUnauthorized]+codes[http.StatusTooManyRequests] != 40 {
		t.Fatalf("answers %v: at most %d wrong-password checks may run", codes, auth.LoginFailLimit)
	}
	if code, _ := rig.browser(t).do("POST", "/api/auth/login", map[string]string{"name": "bob", "password": "bob-password"}); code != http.StatusTooManyRequests {
		t.Errorf("the right password after the limit: %d", code)
	}
}
