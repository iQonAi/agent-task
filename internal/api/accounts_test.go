package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iQonAi/agent-task/internal/creds"
)

// TestConcurrentAddKeepsTheSavedSecret sends two adds for the same new
// account at once, many times. Exactly one must be saved and the other
// refused with 409, and the secret on disk must be the saved one's.
func TestConcurrentAddKeepsTheSavedSecret(t *testing.T) {
	srv := newTestServer(t)
	secrets, err := creds.NewDir(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	srv.secrets = secrets
	h := srv.Handler()

	for i := range 25 {
		name := fmt.Sprintf("acct-%d", i)
		var wg sync.WaitGroup
		var codes [2]int
		for j := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body, _ := json.Marshal(AddAccountRequest{Name: name, Auth: "api_key", Secret: fmt.Sprintf("fake-secret-%d", j)})
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/accounts", strings.NewReader(string(body))))
				codes[j] = rec.Code
			}()
		}
		wg.Wait()

		winner := -1
		for j, code := range codes {
			if code == http.StatusCreated {
				winner = j
			}
		}
		if winner < 0 || codes[1-winner] != http.StatusConflict {
			t.Fatalf("%s: codes = %v, want one 201 and one 409", name, codes)
		}
		if got, err := secrets.Read(name); err != nil || got != fmt.Sprintf("fake-secret-%d", winner) {
			t.Fatalf("%s: secret on disk is not the saved request's (err %v)", name, err)
		}
	}
}
