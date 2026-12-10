package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

type monitoringReply struct {
	Schema     int        `json:"schema"`
	OK         bool       `json:"ok"`
	Monitoring Monitoring `json:"monitoring"`
}

type observationReceipt struct {
	Schema          int    `json:"schema"`
	ObserverID      string `json:"observerId"`
	ObservedAt      int64  `json:"observedAt"`
	CheckedAt       int64  `json:"checkedAt"`
	FreshUntil      int64  `json:"freshUntil"`
	RelayAcceptedAt int64  `json:"relayAcceptedAt,omitempty"`
}

var observerIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func monitoringInWindow(checked, expires, now int64, maxAge time.Duration) bool {
	seconds := int64(maxAge / time.Second)
	return checked > 0 && checked <= now && expires > now &&
		now-checked <= seconds && expires-checked <= seconds
}

func relayAgeBudget(required bool, maxAge, relayAge time.Duration) (time.Duration, error) {
	if relayAge != 0 && relayAge < time.Second {
		return 0, errors.New("relay acceptance age budget must be at least one second")
	}
	if required && relayAge == 0 {
		return maxAge, nil
	}
	return relayAge, nil
}

func relayAcceptanceInWindow(accepted, now int64, maxAge time.Duration) bool {
	return accepted > 0 && accepted <= now && now-accepted <= int64(maxAge/time.Second)
}

// observeStatus is a one-shot check for a separately operated observer. The
// caller's clock and age budget constrain replayed replies independently of
// an HTTP 200 or repeated successful requests. It sends no notifications.
func observeStatus(ctx context.Context, endpoint string, maxAge, relayAge time.Duration, clock func() time.Time) (observationReceipt, error) {
	if maxAge < time.Second {
		return observationReceipt{}, errors.New("observer age budget must be at least one second")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return observationReceipt{}, errors.New("observer requires an explicit HTTP(S) monitoring endpoint without user information")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return observationReceipt{}, errors.New("invalid monitoring request")
	}
	req.Header.Set("Cache-Control", "no-cache")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return observationReceipt{}, errors.New("monitoring endpoint is unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return observationReceipt{}, errors.New("monitoring endpoint is not healthy")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (32<<10)+1))
	if err != nil || len(data) > 32<<10 {
		return observationReceipt{}, errors.New("monitoring response is incomplete or oversized")
	}
	var reply monitoringReply
	d := json.NewDecoder(bytes.NewReader(data))
	if d.Decode(&reply) != nil || d.Decode(new(any)) != io.EOF || reply.Schema != 1 {
		return observationReceipt{}, errors.New("unsupported monitoring response")
	}
	now := clock().Unix()
	m := reply.Monitoring
	if !reply.OK || m.State != "fresh" || m.Failure != "" {
		return observationReceipt{}, errors.New("monitoring has not established a fresh successful round")
	}
	if !monitoringInWindow(m.CheckedAt, m.FreshUntil, now, maxAge) {
		return observationReceipt{}, errors.New("monitoring evidence is expired or outside the independent age budget")
	}
	n := m.Notifications
	if n.State == "failed" {
		return observationReceipt{}, errors.New("notification path reports a failed relay attempt")
	}
	receipt := observationReceipt{
		Schema: 1, ObservedAt: now, CheckedAt: m.CheckedAt, FreshUntil: m.FreshUntil,
	}
	if relayAge > 0 {
		if n.State != "accepted" || n.AttemptedAt <= 0 || n.AcceptedAt < n.AttemptedAt ||
			!relayAcceptanceInWindow(n.AcceptedAt, now, relayAge) {
			return observationReceipt{}, errors.New("recent SMTP relay acceptance has not been established")
		}
		receipt.RelayAcceptedAt = n.AcceptedAt
	}
	return receipt, nil
}

func observerCommand(args []string, in io.Reader, out io.Writer) error {
	if len(args) > 0 && args[0] == "verify" {
		return verifyObservationCommand(args[1:], in, out, time.Now)
	}
	fs := flag.NewFlagSet("observe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	endpoint := fs.String("url", "", "explicit monitoring /healthz endpoint")
	maxAge := fs.Duration("max-age", 11*time.Minute, "independent maximum age and declared freshness window")
	relay := fs.Bool("require-relay-acceptance", false, "also require a recent observed SMTP relay acceptance; does not prove recipient delivery")
	maxRelayAge := fs.Duration("max-relay-age", 0, "require SMTP relay acceptance within this age; zero uses -max-age when explicitly required")
	id := fs.String("receipt-id", "", "emit a JSON receipt with this observer ID on success")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return errors.New("invalid observer arguments")
	}
	if *id != "" && !observerIDPattern.MatchString(*id) {
		return errors.New("invalid observer receipt ID")
	}
	relayAge, err := relayAgeBudget(*relay, *maxAge, *maxRelayAge)
	if err != nil {
		return err
	}
	receipt, err := observeStatus(context.Background(), *endpoint, *maxAge, relayAge, time.Now)
	if err != nil {
		return err
	}
	if *id != "" {
		receipt.ObserverID = *id
		return json.NewEncoder(out).Encode(receipt)
	}
	_, err = fmt.Fprintln(out, "Probe freshness verified. Recipient delivery and independent observer placement remain operator acceptance requirements.")
	return err
}

func verifyObservationCommand(args []string, in io.Reader, out io.Writer, clock func() time.Time) error {
	fs := flag.NewFlagSet("observe verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.String("receipt-id", "", "expected observer ID")
	maxAge := fs.Duration("max-age", 11*time.Minute, "independent maximum age of the producer round")
	maxGap := fs.Duration("max-gap", 0, "maximum interval since the last successful observation")
	relay := fs.Bool("require-relay-acceptance", false, "require a recent relay acceptance recorded by the observer")
	maxRelayAge := fs.Duration("max-relay-age", 0, "require recorded SMTP relay acceptance within this age; zero uses -max-age when explicitly required")
	if fs.Parse(args) != nil || fs.NArg() != 0 || !observerIDPattern.MatchString(*id) ||
		*maxAge < time.Second || *maxGap < time.Second {
		return errors.New("invalid observation verification arguments")
	}
	relayAge, err := relayAgeBudget(*relay, *maxAge, *maxRelayAge)
	if err != nil {
		return err
	}
	const limit = 1024
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || len(data) > limit {
		return errors.New("observation receipt is incomplete or oversized")
	}
	var receipt observationReceipt
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&receipt) != nil || decoder.Decode(new(any)) != io.EOF ||
		receipt.Schema != 1 || receipt.ObserverID != *id {
		return errors.New("observation receipt is absent, invalid or for another observer")
	}
	now := clock().Unix()
	if receipt.ObservedAt <= 0 || receipt.ObservedAt > now ||
		now-receipt.ObservedAt >= int64(*maxGap/time.Second) {
		return errors.New("no successful observation within the configured interval")
	}
	if receipt.CheckedAt > receipt.ObservedAt ||
		!monitoringInWindow(receipt.CheckedAt, receipt.FreshUntil, now, *maxAge) {
		return errors.New("monitoring evidence is expired or outside the independent age budget")
	}
	if receipt.RelayAcceptedAt < 0 || receipt.RelayAcceptedAt > receipt.ObservedAt ||
		(relayAge > 0 && !relayAcceptanceInWindow(receipt.RelayAcceptedAt, now, relayAge)) {
		return errors.New("recent SMTP relay acceptance has not been established")
	}
	_, err = fmt.Fprintln(out, "Observation receipt freshness verified.")
	return err
}
