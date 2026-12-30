package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"immich-video-optimizer/config"
	"immich-video-optimizer/engine"
	"immich-video-optimizer/immich"
)

func TestPipelineCopiesTagsAndStackBeforeDeletingOriginal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var events []string
	var deletedOriginal, rolledBack bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("source"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
			events = append(events, "get-original")
			_, _ = w.Write([]byte(`{"id":"original","type":"VIDEO","exifInfo":{"description":"Summer trip"},"isFavorite":false,"tags":[{"id":"tag-a","name":"A"},{"id":"tag-b","name":"B"}],"stack":{"id":"stack-1","primaryAssetId":"original"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte(`{"id":"tracking"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
			_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/assets/replacement":
			events = append(events, "description")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/tags/"):
			events = append(events, "tag:"+strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/tags/"), "/assets"))
			_, _ = w.Write([]byte(`[{"id":"replacement","success":true}]`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
			var body struct {
				SourceID    string `json:"sourceId"`
				TargetID    string `json:"targetId"`
				Albums      bool   `json:"albums"`
				Favorite    bool   `json:"favorite"`
				SharedLinks bool   `json:"sharedLinks"`
				Sidecar     bool   `json:"sidecar"`
				Stack       bool   `json:"stack"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.SourceID != "original" || body.TargetID != "replacement" || !body.Stack || body.Albums || body.Favorite || body.SharedLinks || body.Sidecar {
				t.Errorf("unexpected stack-copy payload: %+v", body)
			}
			events = append(events, "stack")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/stacks/stack-1":
			var body struct {
				PrimaryAssetID string `json:"primaryAssetId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.PrimaryAssetID != "replacement" {
				t.Errorf("unexpected stack update payload: %+v", body)
			}
			events = append(events, "stack-primary")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/albums/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "original") {
				deletedOriginal = true
				events = append(events, "delete-original")
			} else if strings.Contains(string(body), "replacement") {
				rolledBack = true
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	p := newMetadataTransferTestPipeline(t, server)
	err := runMetadataTransferTestPipeline(p)
	if err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}
	if !deletedOriginal || rolledBack {
		t.Fatalf("expected original deletion only; deletedOriginal=%v rolledBack=%v", deletedOriginal, rolledBack)
	}
	if strings.Join(events, ",") != "get-original,description,tag:tag-a,tag:tag-b,stack,stack-primary,delete-original" {
		t.Fatalf("unexpected transfer order: %v", events)
	}
}

func TestPipeline_TagLookupFailureKeepsOriginalBeforeUploading(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var originalDetailRead, originalDeleted, replacementUploaded bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("source"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
			originalDetailRead = true
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte(`{"id":"tracking"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
			replacementUploaded = true
			_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "original") {
				originalDeleted = true
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	p := newMetadataTransferTestPipeline(t, server)
	err := runMetadataTransferTestPipeline(p)
	if err == nil {
		t.Fatal("expected tag lookup failure to fail the pipeline")
	}
	if !originalDetailRead || originalDeleted || replacementUploaded {
		t.Fatalf("unsafe failure handling: detailRead=%v originalDeleted=%v replacementUploaded=%v", originalDetailRead, originalDeleted, replacementUploaded)
	}
}

func newMetadataTransferTestPipeline(t *testing.T, server *httptest.Server) *Pipeline {
	t.Helper()
	tmp := t.TempDir()
	ffmpeg := filepath.Join(tmp, "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nfor arg do last_arg=\"$arg\"; done\necho 'small' > \"$last_arg\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	exiftool := filepath.Join(tmp, "exiftool")
	if err := os.WriteFile(exiftool, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	p, err := NewPipelineWithBinaries(&config.Config{URL: server.URL, APIKey: "test-key", ConcurrentEncoders: 1}, &engine.BinaryManager{FFmpegPath: ffmpeg, ExifToolPath: exiftool})
	if err != nil {
		t.Fatal(err)
	}
	p.Client().SetHTTPClient(&http.Client{Transport: &testRoundTripper{handler: server.Config.Handler}})
	return p
}

func runMetadataTransferTestPipeline(p *Pipeline) error {
	ch := make(chan interface{}, 32)
	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range ch {
			if complete, ok := msg.(PipelineVideoCompleteMsg); ok && complete.Err != nil {
				gotErr = complete.Err
			}
		}
	}()
	p.Run(context.Background(), []immich.Asset{{ID: "original", Type: "VIDEO", OriginalFileName: "original.mp4", Size: 10000}}, ch)
	<-done
	return gotErr
}

func TestPipeline_TagOrStackTransferFailureRollsBackReplacement(t *testing.T) {
	for _, failingPath := range []string{"/api/tags/tag-a/assets", "/api/assets/copy", "/api/stacks/stack-1"} {
		t.Run(strings.TrimPrefix(failingPath, "/api/"), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			var originalDeleted, replacementRolledBack bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
					_, _ = w.Write([]byte("source"))
				case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
					_, _ = w.Write([]byte(`{"id":"original","type":"VIDEO","tags":[{"id":"tag-a","name":"A"}],"stack":{"id":"stack-1","primaryAssetId":"original"}}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
					_, _ = w.Write([]byte("[]"))
				case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
					_, _ = w.Write([]byte(`{"id":"tracking"}`))
				case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
					_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
				case r.Method == http.MethodPatch && r.URL.Path == "/api/stacks/stack-1" && failingPath == "/api/stacks/stack-1":
					w.WriteHeader(http.StatusInternalServerError)
				case r.Method == http.MethodPut && r.URL.Path == failingPath && failingPath != "/api/stacks/stack-1":
					w.WriteHeader(http.StatusInternalServerError)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/tags/"):
					_, _ = w.Write([]byte(`[{"id":"replacement","success":true}]`))
				case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/albums/"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
					body, _ := io.ReadAll(r.Body)
					if strings.Contains(string(body), "original") {
						originalDeleted = true
					} else if strings.Contains(string(body), "replacement") {
						replacementRolledBack = true
					}
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()

			p := newMetadataTransferTestPipeline(t, server)
			if err := runMetadataTransferTestPipeline(p); err == nil {
				t.Fatal("expected metadata transfer failure")
			}
			if originalDeleted || !replacementRolledBack {
				t.Fatalf("unsafe failure handling: originalDeleted=%v replacementRolledBack=%v", originalDeleted, replacementRolledBack)
			}
		})
	}
}

func TestPipelineUntaggedAndNonStackedAssetSucceeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var copyCalled, tagCalled, originalDeleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("source"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
			// Asset without tags or stack (omitted in JSON)
			_, _ = w.Write([]byte(`{"id":"original","type":"VIDEO","isFavorite":false}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte(`{"id":"tracking"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
			_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/tags/"):
			tagCalled = true
			_, _ = w.Write([]byte(`[{"id":"replacement","success":true}]`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
			copyCalled = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "original") {
				originalDeleted = true
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	p := newMetadataTransferTestPipeline(t, server)
	if err := runMetadataTransferTestPipeline(p); err != nil {
		t.Fatalf("expected pipeline to succeed for untagged/non-stacked asset: %v", err)
	}
	if !originalDeleted {
		t.Fatal("expected original asset to be deleted after successful optimization")
	}
	if copyCalled {
		t.Fatal("unexpected call to /api/assets/copy for non-stacked asset")
	}
	if tagCalled {
		t.Fatal("unexpected call to /api/tags/ for untagged asset")
	}
}

func TestPipelineSafetyGuardErrorDescriptions(t *testing.T) {
	tests := []struct {
		name             string
		origJSON         string
		failAlbum        bool
		failFav          bool
		failDesc         bool
		failTag          bool
		failStack        bool
		failStackPrimary bool
		expectedErr      string
	}{
		{
			name:        "album only",
			origJSON:    `{"id":"original","type":"VIDEO"}`,
			failAlbum:   true,
			expectedErr: "failed to transfer album membership; original asset preserved",
		},
		{
			name:        "favorite only",
			origJSON:    `{"id":"original","type":"VIDEO","isFavorite":true}`,
			failFav:     true,
			expectedErr: "failed to transfer favorite status; original asset preserved",
		},
		{
			name:        "description only",
			origJSON:    `{"id":"original","type":"VIDEO","exifInfo":{"description":"Summer trip"}}`,
			failDesc:    true,
			expectedErr: "failed to transfer description; original asset preserved",
		},
		{
			name:        "tags only",
			origJSON:    `{"id":"original","type":"VIDEO","tags":[{"id":"tag-1","name":"T"}]}`,
			failTag:     true,
			expectedErr: "failed to transfer tags; original asset preserved",
		},
		{
			name:        "stack only",
			origJSON:    `{"id":"original","type":"VIDEO","stack":{"id":"s1","primaryAssetId":"original"}}`,
			failStack:   true,
			expectedErr: "failed to transfer stack membership; original asset preserved",
		},
		{
			name:             "stack primary only",
			origJSON:         `{"id":"original","type":"VIDEO","stack":{"id":"s1","primaryAssetId":"original"}}`,
			failStackPrimary: true,
			expectedErr:      "failed to transfer stack membership; original asset preserved",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
					_, _ = w.Write([]byte("source"))
				case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
					_, _ = w.Write([]byte(tc.origJSON))
				case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
					if tc.failAlbum {
						_, _ = w.Write([]byte(`[{"id":"user-album","albumName":"Vacation"}]`))
					} else {
						_, _ = w.Write([]byte("[]"))
					}
				case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
					_, _ = w.Write([]byte(`{"id":"tracking"}`))
				case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "user-album"):
					if tc.failAlbum {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
					_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
				case r.Method == http.MethodPatch && r.URL.Path == "/api/assets/replacement":
					if tc.failFav || tc.failDesc {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/tags/"):
					if tc.failTag {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = w.Write([]byte(`[{"id":"replacement","success":true}]`))
				case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
					if tc.failStack {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPatch && r.URL.Path == "/api/stacks/s1":
					if tc.failStackPrimary {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()

			p := newMetadataTransferTestPipeline(t, server)
			err := runMetadataTransferTestPipeline(p)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if err.Error() != tc.expectedErr {
				t.Fatalf("error mismatch:\n  got:  %q\n  want: %q", err.Error(), tc.expectedErr)
			}
		})
	}
}

func TestPipelineNonPrimaryStackMemberDoesNotUpdatePrimary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var stackPrimaryCalled, copyCalled, originalDeleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original/original":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("source"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/assets/original":
			// Original is a stack member, but NOT the primary asset
			_, _ = w.Write([]byte(`{"id":"original","type":"VIDEO","isFavorite":false,"stack":{"id":"stack-1","primaryAssetId":"other-asset"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
			_, _ = w.Write([]byte(`{"id":"tracking"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
			_, _ = w.Write([]byte(`{"id":"replacement","type":"VIDEO"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
			copyCalled = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/stacks/"):
			stackPrimaryCalled = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
			originalDeleted = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	p := newMetadataTransferTestPipeline(t, server)
	if err := runMetadataTransferTestPipeline(p); err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}
	if !copyCalled {
		t.Error("expected CopyAssetStack to be called")
	}
	if stackPrimaryCalled {
		t.Error("stack primary update should not be called when original asset is not primary")
	}
	if !originalDeleted {
		t.Error("expected original asset to be deleted")
	}
}

func TestTransferAssetMetadata_Direct(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/api/albums/alb-1/assets"):
			calls = append(calls, "album")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/assets/new-asset":
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, ok := body["isFavorite"]; ok {
				calls = append(calls, "favorite")
			}
			if _, ok := body["description"]; ok {
				calls = append(calls, "description")
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/api/tags/tag-1/assets"):
			calls = append(calls, "tag")
			_, _ = w.Write([]byte(`[{"id":"new-asset","success":true}]`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/assets/copy":
			calls = append(calls, "stack-copy")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/stacks/stk-1":
			calls = append(calls, "stack-primary")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	p := newMetadataTransferTestPipeline(t, server)
	origAsset := &immich.Asset{
		ID:       "orig-asset",
		ExifInfo: immich.ExifInfo{Description: "Holiday"},
		Tags:     []immich.Tag{{ID: "tag-1", Name: "Vacation"}},
		Stack:    &immich.AssetStack{ID: "stk-1", PrimaryAssetID: "orig-asset"},
	}
	origAlbums := []immich.Album{
		{ID: "alb-1", AlbumName: "Trips"},
		{ID: "tracking-id", AlbumName: "Immich-Optimizer-InProgress"}, // should be skipped
	}

	err := p.transferAssetMetadata(context.Background(), origAsset, "new-asset", origAlbums, true, "tracking-id")
	if err != nil {
		t.Fatalf("unexpected error in transferAssetMetadata: %v", err)
	}

	expectedCalls := "album,favorite,description,tag,stack-copy,stack-primary"
	if strings.Join(calls, ",") != expectedCalls {
		t.Fatalf("expected call sequence %q, got %q", expectedCalls, strings.Join(calls, ","))
	}
}
