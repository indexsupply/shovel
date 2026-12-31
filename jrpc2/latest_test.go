package jrpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLatestConcurrentPollerRecovery(t *testing.T) {
	failedPolls := make(chan struct{}, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.ID == "1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			select {
			case failedPolls <- struct{}{}:
			default:
			}
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"latest","result":{"number":"0x64","hash":"0x0102000000000000000000000000000000000000000000000000000000000000"}}`))
	}))
	defer server.Close()

	client := New(server.URL).WithPollDuration(time.Millisecond).WithMaxReads(1_000_000)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var callers sync.WaitGroup
	wantHash := [32]byte{1, 2}
	for i := 0; i < 32; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for ctx.Err() == nil {
				n, hash, err := client.Latest(ctx, server.URL, 99)
				if ctx.Err() != nil {
					return
				}
				if err != nil || n != 100 || !bytes.Equal(hash, wantHash[:]) {
					t.Errorf("head after poller failure = (%d, %x, %v); want (100, %x, nil)", n, hash, err, wantHash)
					return
				}
			}
		}()
	}
	defer callers.Wait()
	defer cancel()
	for i := 0; i < 100; i++ {
		select {
		case <-failedPolls:
		case <-ctx.Done():
			t.Fatalf("poller did not recover after %d failures: %v", i, ctx.Err())
		}
	}
}

func TestLatestOneShotDoesNotPoll(t *testing.T) {
	unsolicited := make(chan struct{}, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if requests.Add(1) > 1 {
			select {
			case unsolicited <- struct{}{}:
			default:
			}
			// An error also stops any leaked poller when the regression fails.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"latest","result":{"number":"0x64","hash":"0x0102"}}`))
	}))
	defer server.Close()

	client := New(server.URL).WithPollDuration(time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	n, hash, err := client.Latest(ctx, server.URL, 0)
	cancel()
	if err != nil || n != 100 || string(hash) != "\x01\x02" {
		t.Fatalf("one-shot head = (%d, %x, %v); want (100, 0102, nil)", n, hash, err)
	}
	select {
	case <-unsolicited:
		t.Fatal("one-shot lookup left a background RPC poller")
	case <-time.After(100 * time.Millisecond):
	}
}

// A proxy can answer again before it knows a head. Neither the lookup nor the
// background poller may bring the process down.
func TestLatestWithoutHeader(t *testing.T) {
	polled := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":null}`))
		if req.ID == "1" { // the poller's fixed ID; lookups use their own
			select {
			case polled <- struct{}{}:
			default:
			}
		}
	}))
	defer server.Close()
	client := New(server.URL).WithPollDuration(time.Millisecond)
	if _, _, err := client.Latest(context.Background(), server.URL, 1); err == nil {
		t.Fatal("accepted a missing head")
	}
	select {
	case <-polled:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not run")
	}
	if _, _, err := client.Latest(context.Background(), server.URL, 1); err == nil {
		t.Fatal("accepted a missing head after the poll")
	}
}
