package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIndependentObserverRejectsOutagesAndUntrustedFreshness(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, phase := range []string{"fresh", "stale", "host-death", "failed-prober", "future-clock", "long-window", "missing-schema", "false-ok", "notification-failure", "relay-unverified", "relay-accepted", "relay-old", "relay-reordered", "redirect", "html", "trailing-json", "oversized"} {
		t.Run(phase, func(t *testing.T) {
			r := monitoringReply{Schema: 1, OK: true, Monitoring: Monitoring{State: "fresh", CheckedAt: now.Add(-time.Minute).Unix(), FreshUntil: now.Add(10 * time.Minute).Unix(), Notifications: Notification{State: "unverified"}}}
			require := strings.HasPrefix(phase, "relay-")
			switch phase {
			case "stale":
				r.Monitoring.CheckedAt = now.Add(-time.Hour).Unix()
				r.Monitoring.FreshUntil = now.Add(-time.Minute).Unix()
			case "failed-prober":
				r.Monitoring.State = "failed"
			case "future-clock":
				r.Monitoring.CheckedAt = now.Add(time.Second).Unix()
			case "long-window":
				r.Monitoring.FreshUntil = now.Add(time.Hour).Unix()
			case "missing-schema":
				r.Schema = 0
			case "false-ok":
				r.OK = false
			case "notification-failure":
				r.Monitoring.Notifications.State = "failed"
			case "relay-accepted", "relay-old", "relay-reordered":
				r.Monitoring.Notifications = Notification{State: "accepted", AttemptedAt: now.Add(-time.Minute).Unix(), AcceptedAt: now.Add(-30 * time.Second).Unix()}
			}
			if phase == "relay-old" {
				r.Monitoring.Notifications.AcceptedAt = now.Add(-time.Hour).Unix()
			}
			if phase == "relay-reordered" {
				r.Monitoring.Notifications.AttemptedAt = now.Unix()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch phase {
				case "redirect":
					http.Redirect(w, req, "https://unused.fixture.invalid", 302)
					return
				case "html":
					w.Write([]byte("<html>operational</html>"))
					return
				case "oversized":
					w.Write([]byte(strings.Repeat(" ", 33<<10)))
					return
				}
				json.NewEncoder(w).Encode(r)
				if phase == "trailing-json" {
					w.Write([]byte("{}"))
				}
			}))
			t.Cleanup(srv.Close)
			if phase == "host-death" {
				srv.Close()
			}
			_, err := observeStatus(context.Background(), srv.URL, 11*time.Minute, require, func() time.Time { return now })
			want := phase == "fresh" || phase == "relay-accepted"
			if (err == nil) != want {
				t.Fatalf("observer decision differs: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), srv.URL) {
				t.Fatal("observer exposed its private endpoint")
			}
		})
	}
}

func TestObserverDeadlineAndActualCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := observeStatus(ctx, srv.URL, time.Minute, false, time.Now); err == nil {
		t.Fatal("nonresponding endpoint looked healthy")
	}
	w, at := freshWatcher(t)
	w.now = time.Now
	w.lastAt = time.Now().Truncate(time.Second)
	w.last["rpc"] = Check{At: at, Status: OK}
	health := httptest.NewServer(w.API())
	defer health.Close()
	var output bytes.Buffer
	if err := observerCommand([]string{"-url", health.URL + "/healthz"}, nil, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Recipient delivery") {
		t.Fatal("observer overstated relay/delivery evidence")
	}
	output.Reset()
	if observerCommand([]string{"-url", health.URL + "/healthz", "-require-relay-acceptance", "-receipt-id", "fixture"}, nil, &output) == nil {
		t.Fatal("unverified relay was accepted")
	}
	if output.Len() != 0 {
		t.Fatal("a failed observation emitted a receipt")
	}
	if observerCommand([]string{"-url", "http://user:secret@fixture.invalid"}, nil, &output) == nil {
		t.Fatal("user information was accepted")
	}
	if err := observerCommand([]string{"-url", health.URL + "/healthz", "-receipt-id", "fixture"}, nil, &output); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(output.Bytes(), []byte(health.URL)) {
		t.Fatal("receipt included the endpoint")
	}
	args := []string{"verify", "-receipt-id", "fixture", "-max-gap", "2m"}
	if err := observerCommand(args, &output, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify command refused a fresh receipt: %v", err)
	}
}

func TestObserverReceiptExpiresIndependentlyOfProducerRound(t *testing.T) {
	const observedAt = 1_800_000_000
	original := observationReceipt{
		Schema: 1, ObserverID: "fixture", ObservedAt: observedAt,
		CheckedAt: observedAt - 60, FreshUntil: observedAt + 300,
		RelayAcceptedAt: observedAt - 30,
	}
	for _, tc := range []struct {
		name    string
		now     int64
		gap     string
		edit    func(*observationReceipt)
		wantErr string
	}{
		{"before missed run", observedAt + 119, "2m", nil, ""},
		{"missed run at boundary", observedAt + 120, "2m", nil, "no successful observation"},
		{"producer expired first", observedAt + 300, "6m", nil, "monitoring evidence is expired"},
		{"receipt in the future", observedAt - 1, "2m", nil, "no successful observation"},
		{"different observer", observedAt, "2m", func(r *observationReceipt) { r.ObserverID = "secondary" }, "another observer"},
		{"round after receipt", observedAt + 10, "2m", func(r *observationReceipt) { r.CheckedAt = observedAt + 5 }, "monitoring evidence is expired"},
		{"missing relay acceptance", observedAt, "2m", func(r *observationReceipt) { r.RelayAcceptedAt = 0 }, "relay acceptance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := original
			if tc.edit != nil {
				tc.edit(&receipt)
			}
			data, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			args := []string{"-receipt-id", "fixture", "-max-gap", tc.gap, "-require-relay-acceptance"}
			err = verifyObservationCommand(args, bytes.NewReader(data), &out,
				func() time.Time { return time.Unix(tc.now, 0) })
			if tc.wantErr == "" {
				if err != nil || out.Len() == 0 {
					t.Fatalf("fresh receipt did not verify: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || out.Len() != 0 {
				t.Fatalf("got %v, want refusal containing %q and no stdout", err, tc.wantErr)
			}
		})
	}
}

func TestObserverVerificationRequiresBoundedReceiptAndExplicitInterval(t *testing.T) {
	now := time.Now
	for _, input := range []string{"", "{}", strings.Repeat(" ", 1025)} {
		args := []string{"-receipt-id", "fixture", "-max-gap", "2m"}
		if verifyObservationCommand(args, strings.NewReader(input), &bytes.Buffer{}, now) == nil {
			t.Fatal("absent, incomplete or oversized receipt was accepted")
		}
	}
	if verifyObservationCommand([]string{"-receipt-id", "fixture"}, nil, &bytes.Buffer{}, now) == nil {
		t.Fatal("verifier accepted an unspecified maximum interval")
	}
}
