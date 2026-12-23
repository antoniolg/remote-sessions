package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTitlesPagesAndNormalizes(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "cse_A", "title": "Compra de café"}}, "next_cursor": "p2"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "cse_B", "title": "Trackers privados"}, {"id": "cse_C", "title": ""}}})
	}))
	defer srv.Close()
	titles := &Titles{Token: func() (string, error) { return "tok", nil }, BaseURL: srv.URL, Client: srv.Client()}
	titles.Refresh(context.Background())
	if got := titles.Title("session_A"); got != "Compra de café" {
		t.Fatalf("session_A = %q", got)
	}
	if got := titles.Title("cse_B"); got != "Trackers privados" {
		t.Fatalf("cse_B = %q", got)
	}
	if got := titles.Title("session_C"); got != "" {
		t.Fatalf("empty title kept: %q", got)
	}
	titles.Refresh(context.Background()) // cached for a minute
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestTitlesErrorKeepsNothingAndNilSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	titles := &Titles{Token: func() (string, error) { return "tok", nil }, BaseURL: srv.URL, Client: srv.Client()}
	titles.Refresh(context.Background())
	if got := titles.Title("session_A"); got != "" {
		t.Fatalf("got %q after error", got)
	}
	var none *Titles
	none.Refresh(context.Background())
	if none.Title("session_A") != "" {
		t.Fatal("nil Titles should return empty")
	}
}
