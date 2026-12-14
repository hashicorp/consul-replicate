// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeConsul is a minimal Consul HTTP API that serves the source KV prefix
// "global" in dc1 from a scripted list of responses and records writes made
// to the local (destination) datacenter.
type fakeConsul struct {
	mu        sync.Mutex
	responses []func(w http.ResponseWriter) // consumed in order; last one repeats
	calls     int
	writes    chan string
}

func newFakeConsul(t *testing.T, responses ...func(w http.ResponseWriter)) (*fakeConsul, *httptest.Server) {
	t.Helper()
	f := &fakeConsul{responses: responses, writes: make(chan string, 100)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeConsul) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/v1/agent/self":
		fmt.Fprint(w, `{"Config":{"Datacenter":"dc2"}}`)
	case r.URL.Path == "/v1/kv/global" && q.Get("dc") == "dc1":
		f.mu.Lock()
		resp := f.responses[min(f.calls, len(f.responses)-1)]
		f.calls++
		f.mu.Unlock()
		resp(w)
	case r.URL.Path == "/v1/kv/global" && q.Has("keys"):
		fmt.Fprint(w, `["global/test"]`)
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(r.URL.Path, "/v1/kv/global/") {
			f.writes <- strings.TrimPrefix(r.URL.Path, "/v1/kv/") + "=" + string(body)
		}
		fmt.Fprint(w, "true")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func kvListOK(value string, index int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("X-Consul-Index", fmt.Sprint(index))
		fmt.Fprintf(w, `[{"Key":"global/test","Value":%q,"ModifyIndex":%d}]`,
			base64.StdEncoding.EncodeToString([]byte(value)), index)
	}
}

func kvListUnavailable(w http.ResponseWriter) {
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, "rpc error: No path to datacenter")
}

func newTestRunner(t *testing.T, addr string, once bool, attempts int) *Runner {
	t.Helper()
	cfg := Must(fmt.Sprintf(`
		consul {
			address = %q
			retry {
				attempts    = %d
				backoff     = "10ms"
				max_backoff = "20ms"
			}
		}
		prefix {
			source = "global@dc1"
		}`, strings.TrimPrefix(addr, "http://"), attempts))

	r, err := NewRunner(cfg, once)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func waitForWrite(t *testing.T, r *Runner, writes <-chan string, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-writes:
			if got == want {
				return
			}
		case err := <-r.ErrCh:
			t.Fatalf("unexpected runner error: %s", err)
		case <-timeout:
			t.Fatalf("timed out waiting for replication of %q", want)
		}
	}
}

// Regression test: a transient error on the source blocking query must not
// stall the watcher; replication must resume once the source recovers.
func TestRunner_resumesAfterTransientServerError(t *testing.T) {
	f, srv := newFakeConsul(t,
		kvListOK("version-1", 10),
		kvListUnavailable,
		kvListUnavailable,
		kvListOK("version-2", 20),
	)

	r := newTestRunner(t, srv.URL, false, 0)
	go r.Start()
	defer r.Stop()

	waitForWrite(t, r, f.writes, "global/test=version-1")
	waitForWrite(t, r, f.writes, "global/test=version-2")
}

func TestRunner_onceResumesAfterTransientServerError(t *testing.T) {
	f, srv := newFakeConsul(t,
		kvListUnavailable,
		kvListOK("version-1", 10),
	)

	r := newTestRunner(t, srv.URL, true, 0)
	go r.Start()

	waitForWrite(t, r, f.writes, "global/test=version-1")
	select {
	case <-r.DoneCh:
	case err := <-r.ErrCh:
		t.Fatalf("unexpected runner error: %s", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for once mode to finish")
	}
}

// Once retries are exhausted the error must be surfaced so the process exits
// instead of silently hanging.
func TestRunner_reportsErrorAfterRetriesExhausted(t *testing.T) {
	_, srv := newFakeConsul(t, kvListUnavailable)

	r := newTestRunner(t, srv.URL, false, 2)
	go r.Start()
	defer r.Stop()

	select {
	case err := <-r.ErrCh:
		if !strings.Contains(err.Error(), "500") {
			t.Fatalf("expected 500 error, got: %s", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runner to report exhausted retries")
	}
}
