//go:build bridgeprocess && linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Use the Status binary already built for the Bridge/Status process lane.
// The relay and gateway are owned loopback fixtures. The replay endpoint
// serves the original health bytes through their actual lease boundary.
func TestIndependentObserverProcesses(t *testing.T) {
	status := processBinary(t, "B02_PROCESS_STATUS")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var restored atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if restored.Load() && r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/zchan/":
				io.WriteString(w, "<div id=\"form-slot\"></div><script type=\"module\" src=\"/zchan/fixture.js\"></script>")
				return
			case "/zchan/fixture.js":
				io.WriteString(w, "export {}")
				return
			}
		}
		http.Error(w, "controlled gateway failure", http.StatusServiceUnavailable)
	}))
	defer gateway.Close()
	relay, received := smtpFixture(t, "quit-refuse", "data-refuse")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	producer := startOwnedProcessWithEnv(t, ctx, status, []string{
		"SMTP_HOST=" + relay.Host, "SMTP_PORT=" + relay.Port,
		"SMTP_FROM=" + relay.From, "ALERT_TO=" + relay.To[0],
	}, "-listen", address, "-db", filepath.Join(t.TempDir(), "observer-status.db"),
		"-origin", gateway.URL, "-every", "1s", "-retry", "0s", "-slow", "5s")
	health := "http://" + address + "/healthz"
	client := &http.Client{Timeout: time.Second}
	type observation struct {
		code int
		raw  []byte
		body monitoringReply
	}
	await := func(t *testing.T, predicate func(observation) bool) observation {
		t.Helper()
		deadline, ticker := time.NewTimer(12*time.Second), time.NewTicker(40*time.Millisecond)
		defer deadline.Stop()
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("owned process fixture exceeded its lifetime")
			case <-deadline.C:
				t.Fatal("producer did not publish the required monitoring state")
			case <-producer.done:
				producer.joined = true
				producer.output.text(t)
				t.Fatal("Status producer exited before its required monitoring state")
			case <-ticker.C:
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, health, nil)
				if err != nil {
					t.Fatal(err)
				}
				res, err := client.Do(req)
				if err != nil {
					continue
				}
				raw, err := io.ReadAll(io.LimitReader(res.Body, (32<<10)+1))
				res.Body.Close()
				var body monitoringReply
				if err != nil || len(raw) > 32<<10 || json.Unmarshal(raw, &body) != nil || body.Schema != 1 {
					t.Fatal("invalid production health reply")
				}
				if res.Header.Get("Cache-Control") != "no-store" {
					t.Fatal("live health lost its no-store boundary")
				}
				got := observation{res.StatusCode, raw, body}
				if predicate(got) {
					return got
				}
			}
		}
	}

	observerChildren := 0
	observe := func(t *testing.T, endpoint, refusal string) {
		t.Helper()
		childCtx, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		child := startOwnedProcess(t, childCtx, status, "observe", "-url", endpoint, "-max-age", "2m", "-require-relay-acceptance")
		if child.cmd.Process.Pid == producer.cmd.Process.Pid {
			t.Fatal("watcher and observer share a process")
		}
		err := child.wait(t, 7*time.Second)
		output := child.output.text(t)
		const success = "Probe freshness verified."
		if refusal == "" {
			if err != nil || !strings.Contains(output, success) {
				t.Fatalf("separate observer refused fresh monitoring: %v", err)
			}
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(output, refusal) || strings.Contains(output, success) {
				t.Fatalf("observer did not exit with the required refusal: %q", refusal)
			}
		}
		observerChildren++
	}

	var fresh observation
	var replay *httptest.Server
	if !t.Run("fresh-relay-and-replay-control", func(t *testing.T) {
		fresh = await(t, func(got observation) bool {
			m := got.body.Monitoring
			return got.code == http.StatusOK && got.body.OK && m.State == "fresh" &&
				m.Notifications.State == "accepted" && m.Notifications.AcceptedAt > 0
		})
		select {
		case <-received:
		default:
			t.Fatal("fixture relay did not receive the accepted alert body")
		}
		observe(t, health, "")
		body := fresh.raw
		replay = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/healthz" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(body)
		}))
		observe(t, replay.URL+"/healthz", "")
		t.Run("observer-stops-before-producer-expiry", func(t *testing.T) {
			childCtx, stop := context.WithTimeout(ctx, 15*time.Second)
			defer stop()
			child := startOwnedProcess(t, childCtx, status, "observe", "-url",
				replay.URL+"/healthz", "-max-age", "2m", "-require-relay-acceptance",
				"-receipt-id", "fixture")
			if err := child.wait(t, 5*time.Second); err != nil {
				t.Fatalf("observer could not emit receipt: %v", err)
			}
			raw := child.output.text(t)
			var receipt observationReceipt
			if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.ObserverID != "fixture" {
				t.Fatal("observer did not emit the expected receipt")
			}
			verify := func(gap string) (string, error) {
				cmd := exec.CommandContext(childCtx, status, "observe", "verify", "-receipt-id", "fixture",
					"-max-gap", gap, "-max-age", "2m", "-require-relay-acceptance")
				cmd.Env = []string{"TZ=UTC", "GOMAXPROCS=2", "GORACE=atexit_sleep_ms=0"}
				cmd.Stdin = strings.NewReader(raw)
				output := new(processOutput)
				cmd.Stdout, cmd.Stderr = output, output
				cmd.WaitDelay = 2 * time.Second
				err := cmd.Run()
				return output.text(t), err
			}
			if text, err := verify("30s"); err != nil || !strings.Contains(text, "Observation receipt freshness verified.") {
				t.Fatalf("fresh receipt failed in the separate verifier: %v", err)
			}
			const maxGap = 3 * time.Second
			timer := time.NewTimer(time.Until(time.Unix(receipt.ObservedAt+int64(maxGap/time.Second), 0)))
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-childCtx.Done():
				t.Fatal("missed-observation fixture exceeded its deadline")
			}
			if time.Now().Unix() >= receipt.FreshUntil {
				t.Fatal("producer evidence expired before the observation interval elapsed")
			}
			text, err := verify(maxGap.String())
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
				!strings.Contains(text, "no successful observation within the configured interval") {
				t.Fatal("separate verifier did not detect the missed observation")
			}
		})
	}) {
		if replay != nil {
			replay.Close()
		}
		return
	}
	defer replay.Close()
	if !t.Run("relay-refusal-persists", func(t *testing.T) {
		restored.Store(true)
		isFailed := func(got observation) bool {
			m := got.body.Monitoring
			return got.code == http.StatusServiceUnavailable && !got.body.OK && m.State == "failed" &&
				m.Failure == "notification_failed" && m.Notifications.State == "failed"
		}
		failed := await(t, isFailed)
		m := failed.body.Monitoring
		if m.Notifications.AcceptedAt != fresh.body.Monitoring.Notifications.AcceptedAt || m.Notifications.AttemptedAt == 0 {
			t.Fatal("the failed attempt lost the distinct earlier acceptance")
		}
		observe(t, health, "monitoring endpoint is not healthy")
		await(t, func(got observation) bool {
			next := got.body.Monitoring
			return isFailed(got) && next.CheckedAt > m.CheckedAt && next.Notifications == m.Notifications
		})
		if !strings.Contains(producer.output.text(t), "550 fixture refused message") {
			t.Fatal("Status did not observe the controlled SMTP data refusal")
		}
		observe(t, health, "monitoring endpoint is not healthy")
	}) {
		return
	}
	if !t.Run("producer-abrupt-exit", func(t *testing.T) {
		if err := producer.cmd.Process.Kill(); err != nil {
			t.Fatal("could not signal the owned Status producer")
		}
		var exit *exec.ExitError
		err := producer.wait(t, 5*time.Second)
		if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("owned Status producer did not terminate by SIGKILL: %v", err)
		}
		observe(t, health, "monitoring endpoint is unavailable")
	}) {
		return
	}
	if !t.Run("expired-unchanged-replay", func(t *testing.T) {
		expiry := time.Unix(fresh.body.Monitoring.FreshUntil, 0)
		timer := time.NewTimer(time.Until(expiry))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			t.Fatal("fixture expired before the recorded health lease")
		case <-timer.C:
		}
		now := time.Now()
		if now.Before(expiry) || now.Unix()-fresh.body.Monitoring.CheckedAt > 120 {
			t.Fatal("replay control did not reach the original lease boundary within the observer age budget")
		}
		observe(t, replay.URL+"/healthz", "monitoring evidence is expired")
	}) {
		return
	}
	if observerChildren != 6 || !producer.joined {
		t.Fatal("not all owned Status processes completed")
	}
	t.Logf("S01_PROCESS_EVIDENCE observers=%d replay_sha256=%x producer_signal=SIGKILL",
		observerChildren, sha256.Sum256(fresh.raw))
}
