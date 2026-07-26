package viewer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"prompt-recorder/internal/auditstore"
)

const testRecorderToken = "recorder-delete-token-0123456789abcdef"

func TestRecorderDeleterUsesLoopbackBearerEndpoint(t *testing.T) {
	id := strings.Repeat("a", 32)
	var receivedPath string
	var receivedAuthorization string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		receivedAuthorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	deleter, err := NewRecorderDeleter(upstream.URL, testRecorderToken)
	if err != nil {
		t.Fatalf("NewRecorderDeleter() error = %v", err)
	}
	if err := deleter.DeleteRecord(context.Background(), id); err != nil {
		t.Fatalf("DeleteRecord() error = %v", err)
	}
	if receivedPath != "/admin/records/"+id {
		t.Fatalf("upstream path = %q", receivedPath)
	}
	if receivedAuthorization != "Bearer "+testRecorderToken {
		t.Fatal("upstream bearer authorization is missing")
	}
}

func TestRecorderDeleterSendsBulkDeleteSetAndDecodesCounts(t *testing.T) {
	ids := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	var received struct {
		RecordIDs []string `json:"record_ids"`
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/admin/records/bulk-delete" {
			t.Fatalf("unexpected bulk request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+testRecorderToken {
			t.Fatal("bulk request bearer authorization is missing")
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode bulk request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(
			`{"deleted_records":2,"deleted_occurrences":7,"deleted_sources":1}`,
		))
	}))
	defer upstream.Close()

	deleter, err := NewRecorderDeleter(upstream.URL, testRecorderToken)
	if err != nil {
		t.Fatalf("NewRecorderDeleter() error = %v", err)
	}
	result, err := deleter.DeleteRecords(context.Background(), ids)
	if err != nil {
		t.Fatalf("DeleteRecords() error = %v", err)
	}
	if !slices.Equal(received.RecordIDs, ids) ||
		result.DeletedRecords != 2 ||
		result.DeletedOccurrences != 7 ||
		result.DeletedSources != 1 {
		t.Fatalf("unexpected bulk proxy result=%+v request=%+v", result, received)
	}
}

func TestRecorderDeleterMapsNotFoundAndRejectsUnsafeConfiguration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"record_not_found"}}`))
	}))
	defer upstream.Close()
	deleter, err := NewRecorderDeleter(upstream.URL, testRecorderToken)
	if err != nil {
		t.Fatalf("NewRecorderDeleter() error = %v", err)
	}
	if err := deleter.DeleteRecord(context.Background(), strings.Repeat("b", 32)); err != auditstore.ErrNotFound {
		t.Fatalf("DeleteRecord() error = %v, want ErrNotFound", err)
	}

	for _, test := range []struct {
		name  string
		url   string
		token string
	}{
		{name: "remote host", url: "http://example.com:58800", token: testRecorderToken},
		{name: "https", url: "https://127.0.0.1:58800", token: testRecorderToken},
		{name: "path", url: "http://127.0.0.1:58800/prefix", token: testRecorderToken},
		{name: "short token", url: "http://127.0.0.1:58800", token: "short"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewRecorderDeleter(test.url, test.token); err == nil {
				t.Fatal("NewRecorderDeleter() accepted unsafe configuration")
			}
		})
	}
}

func TestRecorderDeleterDoesNotTreatRouteLevel404AsDeleted(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	deleter, err := NewRecorderDeleter(upstream.URL, testRecorderToken)
	if err != nil {
		t.Fatalf("NewRecorderDeleter() error = %v", err)
	}
	err = deleter.DeleteRecord(context.Background(), strings.Repeat("d", 32))
	if err == nil || errors.Is(err, auditstore.ErrNotFound) {
		t.Fatalf("DeleteRecord() route-level 404 error = %v", err)
	}
}

func TestRecorderDeleterMapsLegacyArchiveConflict(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "legacy archives remain", http.StatusConflict)
	}))
	defer upstream.Close()
	deleter, err := NewRecorderDeleter(upstream.URL, testRecorderToken)
	if err != nil {
		t.Fatalf("NewRecorderDeleter() error = %v", err)
	}
	if err := deleter.DeleteRecord(
		context.Background(),
		strings.Repeat("c", 32),
	); !errors.Is(err, auditstore.ErrLegacyArchives) {
		t.Fatalf("DeleteRecord() error = %v, want ErrLegacyArchives", err)
	}
}
