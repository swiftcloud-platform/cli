package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/*
Polling through trouble.

A login waits minutes for a person to approve it in a browser. One dropped
connection or one 502 from a proxy used to end it. These pin what happens
instead: a few failures in a row are waited out, a platform that never answers
is given up on, a redirect is still refused at once, and Ctrl-C does not have
to wait for the poll interval to pass.
*/

// flakyAuth answers the first `bad` polls with status and then approves.
func flakyAuth(t *testing.T, bad int32, status int) (*DeviceFlow, *int32) {
	t.Helper()
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&polls, 1) <= bad {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":600}`))
	}))
	t.Cleanup(srv.Close)
	return &DeviceFlow{AuthBase: srv.URL, Sleep: func(time.Duration) {}}, &polls
}

var testCode = &DeviceCode{DeviceCode: "d", UserCode: "ABCD1234", ExpiresIn: 600, Interval: 1}

func TestPoll_RidesOutAFewServerErrors(t *testing.T) {
	f, polls := flakyAuth(t, MaxPollFailures-1, http.StatusBadGateway)
	tok, err := f.Poll(context.Background(), testCode)
	if err != nil {
		t.Fatalf("a few 502s in a row must not end the login: %v", err)
	}
	if tok.AccessToken != "tok" {
		t.Errorf("token = %+v", tok)
	}
	if got := atomic.LoadInt32(polls); got != MaxPollFailures {
		t.Errorf("polled %d times, want %d", got, MaxPollFailures)
	}
}

func TestPoll_GivesUpOnAPlatformThatNeverAnswers(t *testing.T) {
	f, polls := flakyAuth(t, 1000, http.StatusServiceUnavailable)
	_, err := f.Poll(context.Background(), testCode)
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("want the platform's failure reported, got %v", err)
	}
	if got := atomic.LoadInt32(polls); got != MaxPollFailures {
		t.Errorf("polled %d times before giving up, want %d", got, MaxPollFailures)
	}
}

// Only failures in a row count: an answer in between starts the count again.
func TestPoll_AnAnswerResetsTheFailureCount(t *testing.T) {
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&polls, 1)
		switch {
		case n > 3*MaxPollFailures:
			_, _ = w.Write([]byte(`{"access_token":"tok"}`))
		case n%MaxPollFailures == 0:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	f := &DeviceFlow{AuthBase: srv.URL, Sleep: func(time.Duration) {}}
	if _, err := f.Poll(context.Background(), testCode); err != nil {
		t.Fatalf("failures separated by real answers must not add up: %v", err)
	}
}

// failingTransport drops the first n requests on the floor.
type failingTransport struct {
	left int32
	next http.RoundTripper
}

func (f *failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if atomic.AddInt32(&f.left, -1) >= 0 {
		return nil, errors.New("connection reset by peer")
	}
	return f.next.RoundTrip(r)
}

func TestPoll_RidesOutADroppedConnection(t *testing.T) {
	f, _ := flakyAuth(t, 0, 0)
	f.HTTP = &http.Client{Transport: &failingTransport{left: 2, next: http.DefaultTransport}, CheckRedirect: noRedirects}
	if _, err := f.Poll(context.Background(), testCode); err != nil {
		t.Fatalf("two dropped connections must not end the login: %v", err)
	}
}

func TestPoll_GivesUpWhenTheNetworkStaysDown(t *testing.T) {
	f, _ := flakyAuth(t, 0, 0)
	tr := &failingTransport{left: 1000, next: http.DefaultTransport}
	f.HTTP = &http.Client{Transport: tr, CheckRedirect: noRedirects}
	_, err := f.Poll(context.Background(), testCode)
	if err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("want a could-not-reach error, got %v", err)
	}
	if tried := 1000 - atomic.LoadInt32(&tr.left); tried != MaxPollFailures {
		t.Errorf("tried %d times, want %d", tried, MaxPollFailures)
	}
}

// A redirect is refused, never retried: it would replay the device code at
// wherever the Location points, and waiting does not change that.
func TestPoll_ARedirectIsNotRetried(t *testing.T) {
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&polls, 1)
		w.Header().Set("Location", "https://elsewhere.example/device/token")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	f := &DeviceFlow{AuthBase: srv.URL, Sleep: func(time.Duration) {}}
	_, err := f.Poll(context.Background(), testCode)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("want the redirect refused, got %v", err)
	}
	if got := atomic.LoadInt32(&polls); got != 1 {
		t.Errorf("a redirect was polled %d times, want 1", got)
	}
}

// A denial is an answer, not a failure to get one.
func TestPoll_TerminalAnswersAreNotRetried(t *testing.T) {
	srv, polls := fakeAuth(t, 0, "access_denied")
	_, err := flow(srv).Poll(context.Background(), &DeviceCode{DeviceCode: "dev-123", ExpiresIn: 600, Interval: 1})
	if !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("want ErrAccessDenied, got %v", err)
	}
	if got := atomic.LoadInt32(polls); got != 1 {
		t.Errorf("polled %d times, want 1", got)
	}
}

// With the real sleep, cancelling the context ends the wait at once. It used
// to be a bare time.Sleep, so Ctrl-C waited out the interval — up to a minute.
func TestPoll_CancelInterruptsTheSleepBetweenPolls(t *testing.T) {
	srv, _ := fakeAuth(t, 1000, "")
	f := &DeviceFlow{AuthBase: srv.URL + "/api/auth"} // no Sleep: the real one
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := f.Poll(ctx, &DeviceCode{DeviceCode: "dev-123", ExpiresIn: 600, Interval: 30})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("want context.Canceled, got %v", err)
		}
		if waited := time.Since(start); waited > 5*time.Second {
			t.Errorf("cancel took %s to take effect", waited)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Poll went on sleeping after its context was cancelled")
	}
}
