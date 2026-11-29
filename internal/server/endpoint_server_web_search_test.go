package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-octo/octo-agent/internal/config"
)

// The endpoint editor reads the toggle from GET /api/config/endpoints. If the
// field is missing there, every reload shows the switch as off — and the change
// detection then compares false against absent, so the user can never turn a
// genuinely-enabled endpoint off.
func TestGetEndpoints_IncludesServerWebSearch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := config.Config{
		Endpoints: []config.Endpoint{
			{ID: "ds-on", Provider: "deepseek", ServerWebSearch: true, Models: []config.EndpointModel{{Model: "deepseek-flash"}}},
			{ID: "ds-off", Provider: "deepseek", ServerWebSearch: false, Models: []config.EndpointModel{{Model: "deepseek-flash"}}},
		},
		Default: "ds-on::deepseek-flash",
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	srv := mustServer(t, Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest("GET", "/api/config/endpoints", nil)
	w := httptest.NewRecorder()
	srv.handleGetEndpoints(w, req)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	var out struct {
		Endpoints []struct {
			ID              string `json:"id"`
			ServerWebSearch bool   `json:"server_web_search"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byID := map[string]bool{}
	for _, ep := range out.Endpoints {
		byID[ep.ID] = ep.ServerWebSearch
	}
	if !byID["ds-on"] {
		t.Errorf("ds-on: server_web_search = false, want true")
	}
	if byID["ds-off"] {
		t.Errorf("ds-off: server_web_search = true, want false")
	}
}

// The full round-trip: create with the flag on, read it back, then PATCH it off
// and read again. This is the path the endpoint editor exercises.
func TestEndpoint_ServerWebSearchRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	srv := mustServer(t, Config{Addr: "127.0.0.1:0"})

	// Create with the flag on.
	create := `{"id":"ds","provider":"deepseek","server_web_search":true,"models":[{"model":"deepseek-flash","vision":true}]}`
	req := httptest.NewRequest("POST", "/api/config/endpoints", strings.NewReader(create))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.handleCreateEndpoint(w, req)
	if w.Code != 201 {
		t.Fatalf("create status = %d: %s", w.Code, w.Body.String())
	}

	// GET shows it on.
	req = httptest.NewRequest("GET", "/api/config/endpoints", nil)
	w = httptest.NewRecorder()
	srv.handleGetEndpoints(w, req)
	if !strings.Contains(w.Body.String(), `"server_web_search":true`) {
		t.Errorf("GET after create should show server_web_search:true; got %s", w.Body.String())
	}

	// PATCH it off.
	patch := `{"server_web_search":false}`
	req = httptest.NewRequest("PATCH", "/api/config/endpoints/ds", strings.NewReader(patch))
	req.SetPathValue("id", "ds")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.handleUpdateEndpoint(w, req)
	if w.Code != 200 {
		t.Fatalf("patch status = %d: %s", w.Code, w.Body.String())
	}

	// GET shows it off.
	req = httptest.NewRequest("GET", "/api/config/endpoints", nil)
	w = httptest.NewRecorder()
	srv.handleGetEndpoints(w, req)
	if strings.Contains(w.Body.String(), `"server_web_search":true`) {
		t.Errorf("GET after patch should not show server_web_search:true; got %s", w.Body.String())
	}
}
