package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeMLflow answers the two endpoints modelship uses.
func fakeMLflow(t *testing.T, handler http.HandlerFunc) *MLflow {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	m, err := NewMLflow(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

const ready = `{"model_version":{"name":"fraud","version":"7","source":"s3://models/fraud/7","status":"READY"}}`

func TestResolveByVersion(t *testing.T) {
	m := fakeMLflow(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/2.0/mlflow/model-versions/get" || r.URL.Query().Get("name") != "fraud" || r.URL.Query().Get("version") != "7" {
			t.Errorf("unexpected request %s", r.URL)
		}
		writeJSON(w, 200, ready)
	})
	got, err := m.Resolve(context.Background(), "fraud", "7", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != (Resolved{Name: "fraud", Version: "7", URI: "s3://models/fraud/7"}) {
		t.Fatalf("got %+v", got)
	}
}

func TestResolveByAliasReturnsTheVersionTheAliasPointsAt(t *testing.T) {
	m := fakeMLflow(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/2.0/mlflow/registered-models/alias" || r.URL.Query().Get("alias") != "champion" {
			t.Errorf("unexpected request %s", r.URL)
		}
		writeJSON(w, 200, ready)
	})
	got, err := m.Resolve(context.Background(), "fraud", "", "champion")
	if err != nil || got.Version != "7" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestNamesAreEscapedInTheQuery(t *testing.T) {
	m := fakeMLflow(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != "a b&c=d" {
			t.Errorf("name arrived as %q", r.URL.Query().Get("name"))
		}
		writeJSON(w, 200, ready)
	})
	if _, err := m.Resolve(context.Background(), "a b&c=d", "1", ""); err != nil {
		t.Fatal(err)
	}
}

func TestMissingModelIsErrNotFound(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"404": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 404, `{}`) },
		"error code": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 400, `{"error_code":"RESOURCE_DOES_NOT_EXIST","message":"no"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := fakeMLflow(t, handler).Resolve(context.Background(), "fraud", "9", "")
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestVersionThatIsNotReadyIsRefused(t *testing.T) {
	m := fakeMLflow(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, `{"model_version":{"version":"7","source":"s3://x","status":"PENDING_REGISTRATION"}}`)
	})
	_, err := m.Resolve(context.Background(), "fraud", "7", "")
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("got %v", err)
	}
}

func TestServerErrorsAndGarbageAreErrorsNotResults(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"500":        func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 500, `boom`) },
		"not json":   func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, `<html>`) },
		"incomplete": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, `{"model_version":{"version":"7"}}`) },
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := fakeMLflow(t, handler).Resolve(context.Background(), "fraud", "7", "")
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("want a plain error, got %v", err)
			}
		})
	}
}

func TestTokenIsSentAsABearerToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		writeJSON(w, 200, ready)
	}))
	defer srv.Close()
	m, _ := NewMLflow(srv.URL+"/", "s3cret")
	if _, err := m.Resolve(context.Background(), "fraud", "7", ""); err != nil {
		t.Fatal(err)
	}
}

func TestUnreachableRegistryIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	m, _ := NewMLflow(url, "")
	if _, err := m.Resolve(context.Background(), "fraud", "7", ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestArgumentsAreValidated(t *testing.T) {
	m, _ := NewMLflow("http://localhost:5000", "")
	for _, args := range [][3]string{{"", "1", ""}, {"m", "", ""}, {"m", "1", "alias"}} {
		if _, err := m.Resolve(context.Background(), args[0], args[1], args[2]); err == nil {
			t.Errorf("Resolve%v should fail", args)
		}
	}
	for _, bad := range []string{"", "ftp://x", "localhost:5000", "http://", "::"} {
		if _, err := NewMLflow(bad, ""); err == nil {
			t.Errorf("NewMLflow(%q) should fail", bad)
		}
	}
}

func TestRegistryHonoursContextCancellation(t *testing.T) {
	m := fakeMLflow(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, ready) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Resolve(ctx, "fraud", "7", ""); err == nil {
		t.Fatal("a cancelled context must fail the call")
	}
}
