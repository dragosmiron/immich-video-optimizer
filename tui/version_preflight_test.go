package tui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"immich-video-optimizer/config"
	"immich-video-optimizer/engine"
	"immich-video-optimizer/immich"
	"immich-video-optimizer/orchestrator"
)

func newTestPipelineForServer(t *testing.T, url string) *orchestrator.Pipeline {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.URL = url
	cfg.APIKey = "dummy"
	p, err := orchestrator.NewPipelineWithBinaries(cfg, &engine.BinaryManager{})
	if err != nil {
		t.Fatalf("NewPipelineWithBinaries failed: %v", err)
	}
	return p
}

func TestTestConnectionCmd_RejectsV3WithoutCallingUsersMe(t *testing.T) {
	usersMeCalled := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server/version":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"major":3,"minor":2,"patch":0}`))
		case "/api/users/me":
			usersMeCalled = true
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"u1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	p := newTestPipelineForServer(t, ts.URL)
	msg := testConnectionCmd(p)()
	connMsg, ok := msg.(ConnectionTestedMsg)
	if !ok {
		t.Fatalf("expected ConnectionTestedMsg, got %T", msg)
	}
	if connMsg.Err == nil || !strings.Contains(connMsg.Err.Error(), "Immich v4+ required") {
		t.Fatalf("expected Immich v4+ required error, got %v", connMsg.Err)
	}
	if usersMeCalled {
		t.Error("expected /api/users/me NOT to be called when version check fails")
	}
}

func TestTestConnectionCmd_AcceptsV4(t *testing.T) {
	versionCalled := false
	usersMeCalled := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server/version":
			versionCalled = true
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"major":4,"minor":0,"patch":1}`))
		case "/api/users/me":
			usersMeCalled = true
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"u1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	p := newTestPipelineForServer(t, ts.URL)
	msg := testConnectionCmd(p)()
	connMsg, ok := msg.(ConnectionTestedMsg)
	if !ok {
		t.Fatalf("expected ConnectionTestedMsg, got %T", msg)
	}
	if connMsg.Err != nil {
		t.Fatalf("unexpected error: %v", connMsg.Err)
	}
	if !versionCalled {
		t.Error("expected /api/server/version to be called")
	}
	if !usersMeCalled {
		t.Error("expected /api/users/me to be called")
	}
}

func TestScanVideosCmd_RejectsV3BeforeSearch(t *testing.T) {
	searchCalled := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server/version":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"major":3,"minor":9,"patch":0}`))
		case "/api/search/metadata":
			searchCalled = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	p := newTestPipelineForServer(t, ts.URL)
	msg := scanVideosCmd(context.Background(), p, "MB/min", 100, 1)()
	scanMsg, ok := msg.(ScanCompleteMsg)
	if !ok {
		t.Fatalf("expected ScanCompleteMsg, got %T", msg)
	}
	if scanMsg.Err == nil || !strings.Contains(scanMsg.Err.Error(), "Immich v4+ required") {
		t.Fatalf("expected Immich v4+ required error, got %v", scanMsg.Err)
	}
	if searchCalled {
		t.Error("expected /api/search/metadata NOT to be called when version check fails")
	}
}

func TestPreflightRunPipeline_RejectsV3(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"major":3,"minor":0,"patch":0}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	p := newTestPipelineForServer(t, ts.URL)
	ch := make(chan interface{}, 4)
	preflightRunPipeline(context.Background(), p, []immich.Asset{{ID: "v1"}}, ch)

	msg, ok := <-ch
	if !ok {
		t.Fatal("expected PipelineDoneMsg, channel closed empty")
	}
	done, ok := msg.(orchestrator.PipelineDoneMsg)
	if !ok {
		t.Fatalf("expected PipelineDoneMsg, got %T", msg)
	}
	if done.Err == nil || !strings.Contains(done.Err.Error(), "Immich v4+ required") {
		t.Fatalf("expected Immich v4+ required error, got %v", done.Err)
	}

	// Verify AppModel handles PipelineDoneMsg error by showing setup error
	cfg := config.DefaultConfig()
	m := NewAppModel(cfg, p)
	m.state = ViewDashboard
	updated, _ := m.Update(done)
	um := updated.(*AppModel)
	if um.state != ViewConnectionSetup {
		t.Errorf("expected state ViewConnectionSetup, got %v", um.state)
	}
	if !strings.Contains(um.connectionError, "Immich v4+ required") {
		t.Errorf("expected connectionError containing Immich v4+ required, got %q", um.connectionError)
	}
}

func TestPreflightRunPipeline_RoutesNonVersionErrorsToSetup(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/server/version" {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"server boom"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	p := newTestPipelineForServer(t, ts.URL)
	ch := make(chan interface{}, 4)
	preflightRunPipeline(context.Background(), p, []immich.Asset{{ID: "v1"}}, ch)

	msg := <-ch
	done, ok := msg.(orchestrator.PipelineDoneMsg)
	if !ok {
		t.Fatalf("expected PipelineDoneMsg, got %T", msg)
	}

	cfg := config.DefaultConfig()
	m := NewAppModel(cfg, p)
	m.state = ViewDashboard
	m.failedCount = 1
	m.failedVideos = []failureEntry{{VideoID: "v1", Name: "clip.mp4", Err: "prev err"}}
	m.clearFailedOnStart = true

	updated, _ := m.Update(done)
	um := updated.(*AppModel)
	if um.state != ViewConnectionSetup {
		t.Errorf("expected state ViewConnectionSetup on preflight 500, got %v", um.state)
	}
	if um.connectionError == "" {
		t.Error("expected connectionError to be set on preflight 500")
	}
	if um.failedCount != 1 || len(um.failedVideos) != 1 {
		t.Errorf("expected failedVideos preserved on preflight failure, got count=%d len=%d", um.failedCount, len(um.failedVideos))
	}
	if um.clearFailedOnStart {
		t.Error("expected clearFailedOnStart to be reset to false after preflight failure")
	}
}
