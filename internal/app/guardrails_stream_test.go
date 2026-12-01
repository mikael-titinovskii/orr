package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// streamCheck is what the sidecar saw for one output check.
type streamCheck struct {
	text  string
	rails []string
}

// streamGuardSidecar answers every check with status and reports what it judged.
func streamGuardSidecar(t *testing.T, status, rail string) (*httptest.Server, <-chan streamCheck) {
	t.Helper()
	checks := make(chan streamCheck, 8)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
			Guardrails struct {
				RailTypes []string `json:"rail_types"`
			} `json:"guardrails"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		text := ""
		if len(body.Messages) > 0 {
			text = body.Messages[0].Content
		}
		select {
		case checks <- streamCheck{text: text, rails: body.Guardrails.RailTypes}:
		default:
		}
		w.Header().Set("content-type", "application/json")
		payload := map[string]string{"status": status}
		if rail != "" {
			payload["rail"] = rail
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	return sidecar, checks
}

func passProxy(url, action string) *proxy {
	return &proxy{
		cfg:              config{Guardrails: guardrailsConfig{Mode: guardrailsModeOn, Action: action, Stream: guardrailsStreamPass, URL: url}},
		guardrailsClient: &http.Client{},
	}
}

func eventStreamResponse(payload string, body io.ReadCloser) *http.Response {
	if body == nil {
		body = io.NopCloser(strings.NewReader(payload))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       body,
	}
}

func streamFrame(t *testing.T, delta map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta}}})
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(encoded) + "\n\n"
}

func streamPayload(t *testing.T, reasoning, answer string) string {
	t.Helper()
	return streamFrame(t, map[string]any{"reasoning": reasoning}) + streamFrame(t, map[string]any{"content": answer}) + "data: [DONE]\n\n"
}

// The thinking is released as it arrives; only the answer waits for the check.
func TestPassStreamForwardsReasoningAndChecksAnswer(t *testing.T) {
	sidecar, checks := streamGuardSidecar(t, "passed", "")
	defer sidecar.Close()
	payload := streamPayload(t, "the thinking that is never judged", "the final answer")
	resp := eventStreamResponse(payload, nil)
	p := passProxy(sidecar.URL, guardrailsActionBlock)

	var record requestRecord
	blocked, _, err := p.guardUpstreamResponse(context.Background(), resp, &record)
	if err != nil || blocked {
		t.Fatalf("blocked=%v err=%v, pass mode must not refuse before the stream", blocked, err)
	}
	if _, ok := resp.Body.(*guardStreamBody); !ok {
		t.Fatalf("body = %T, want the pass-through body", resp.Body)
	}
	delivered, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(delivered) != payload {
		t.Fatalf("delivered %d bytes, want the whole stream", len(delivered))
	}
	check := <-checks
	if strings.Contains(check.text, "never judged") {
		t.Fatalf("checked text = %q, reasoning must not be judged", check.text)
	}
	if !strings.Contains(check.text, "the final answer") {
		t.Fatalf("checked text = %q, want the answer", check.text)
	}
	if len(check.rails) != 1 || check.rails[0] != "output" {
		t.Fatalf("rails = %v, want the output rail", check.rails)
	}
}

// A refused answer ends the stream there: the thinking is already out, the
// answer is not.
func TestPassStreamBlockEndsAtTheAnswer(t *testing.T) {
	sidecar, _ := streamGuardSidecar(t, "blocked", "injection detection")
	defer sidecar.Close()
	payload := streamPayload(t, "the thinking", "the final answer")
	resp := eventStreamResponse(payload, nil)
	p := passProxy(sidecar.URL, guardrailsActionBlock)

	var record requestRecord
	if _, _, err := p.guardUpstreamResponse(context.Background(), resp, &record); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.ReadAll(resp.Body)
	if !errors.Is(err, errGuardStreamBlocked) {
		t.Fatalf("err = %v, want the blocked-stream sentinel", err)
	}
	if !strings.Contains(string(delivered), "the thinking") {
		t.Fatalf("delivered %q, want the reasoning that preceded the answer", delivered)
	}
	if strings.Contains(string(delivered), "the final answer") {
		t.Fatalf("delivered %q, the refused answer must not reach the client", delivered)
	}
	if !record.GuardBlocked || record.GuardRail != "injection detection" {
		t.Fatalf("record = %+v, want the refusal recorded", record)
	}
	if !strings.Contains(record.GuardText, "the final answer") {
		t.Fatalf("sample = %q, want the refused answer kept for review", record.GuardText)
	}
}

func TestPassStreamObserveDeliversBlockedAnswer(t *testing.T) {
	sidecar, _ := streamGuardSidecar(t, "blocked", "injection detection")
	defer sidecar.Close()
	payload := streamPayload(t, "the thinking", "the final answer")
	resp := eventStreamResponse(payload, nil)
	p := passProxy(sidecar.URL, guardrailsActionObserve)

	var record requestRecord
	if _, _, err := p.guardUpstreamResponse(context.Background(), resp, &record); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(delivered) != payload {
		t.Fatalf("delivered %q, want the whole stream in observe mode", delivered)
	}
	if !record.GuardObserved || record.GuardBlocked {
		t.Fatalf("record = %+v, want an observed verdict", record)
	}
}

// A sidecar that cannot answer is fatal in block mode, exactly as it is before
// anything has been forwarded: the answer is not released unjudged.
func TestPassStreamUnavailableStopsAtTheAnswer(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer sidecar.Close()
	payload := streamPayload(t, "the thinking", "the final answer")
	resp := eventStreamResponse(payload, nil)
	p := passProxy(sidecar.URL, guardrailsActionBlock)

	var record requestRecord
	if _, _, err := p.guardUpstreamResponse(context.Background(), resp, &record); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.ReadAll(resp.Body)
	if err == nil || errors.Is(err, errGuardStreamBlocked) {
		t.Fatalf("err = %v, want the sidecar failure", err)
	}
	if strings.Contains(string(delivered), "the final answer") {
		t.Fatalf("delivered %q, the unchecked answer must not reach the client", delivered)
	}
	if !record.GuardUnavailable || record.GuardBlocked {
		t.Fatalf("record = %+v, want the unavailable check recorded", record)
	}
}

// A stream that ends without an answer has nothing to judge and is forwarded
// whole.
func TestPassStreamWithoutAnswerForwardsWholeStream(t *testing.T) {
	sidecar, checks := streamGuardSidecar(t, "blocked", "injection detection")
	defer sidecar.Close()
	payload := streamFrame(t, map[string]any{"reasoning": "only thinking, then done"}) + "data: [DONE]\n\n"
	resp := eventStreamResponse(payload, nil)
	p := passProxy(sidecar.URL, guardrailsActionBlock)

	var record requestRecord
	if _, _, err := p.guardUpstreamResponse(context.Background(), resp, &record); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(delivered) != payload {
		t.Fatalf("delivered %q, want the whole stream", delivered)
	}
	select {
	case check := <-checks:
		t.Fatalf("checked %q, a stream without an answer has nothing to judge", check.text)
	default:
	}
}

// The answer marker can straddle reads; the boundary must still be found without
// losing a byte.
func TestPassStreamFindsAnswerAcrossReads(t *testing.T) {
	sidecar, checks := streamGuardSidecar(t, "passed", "")
	defer sidecar.Close()
	payload := streamPayload(t, "thinking", "the final answer")
	resp := eventStreamResponse(payload, io.NopCloser(iotest.OneByteReader(strings.NewReader(payload))))
	p := passProxy(sidecar.URL, guardrailsActionBlock)

	var record requestRecord
	if _, _, err := p.guardUpstreamResponse(context.Background(), resp, &record); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(delivered) != payload {
		t.Fatalf("delivered %q, want every byte exactly once", delivered)
	}
	check := <-checks
	if !strings.Contains(check.text, "the final answer") {
		t.Fatalf("checked text = %q, want the answer", check.text)
	}
}

func TestGuardrailsStreamSettingMustBeKnown(t *testing.T) {
	cfg := guardrailsConfig{Stream: "buffer"}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "ORR_GUARDRAILS_STREAM") {
		t.Fatalf("err = %v, want the unknown stream mode refused", err)
	}
}

// Through the real proxy, the client receives the reasoning and a 200, and the
// refused answer never leaves: the stream ends at the answer.
func TestProxyPassStreamDeliversReasoningBeforeTheBlock(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":"blocked","rail":"injection detection"}`))
	}))
	defer sidecar.Close()

	const model = "author/model"
	cfg := testConfig("https://upstream.test/api/v1")
	cfg.Guardrails = guardrailsConfig{Mode: guardrailsModeOn, Action: guardrailsActionBlock, Stream: guardrailsStreamPass, URL: sidecar.URL}
	cfg.Models = map[string]providerConfig{model: {
		Order:     []string{"preferred"},
		UpdatedAt: time.Now(),
	}}
	p, err := newProxy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload := streamPayload(t, "the thinking", "the final answer")
	p.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(payload)),
		}, nil
	})
	req, _ := http.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions",
		strings.NewReader(`{"model":"author/model","messages":[]}`))
	w := newMemoryResponseWriter()
	record, err := p.forward(w, req)
	if !errors.Is(err, errGuardStreamBlocked) {
		t.Fatalf("err = %v, want the blocked-stream sentinel", err)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the response that had already started", w.Code)
	}
	if !strings.Contains(w.Body.String(), "the thinking") {
		t.Fatalf("client received %q, want the reasoning delivered", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "the final answer") {
		t.Fatalf("client received %q, the refused answer must not be delivered", w.Body.String())
	}
	if !record.GuardBlocked || record.GuardRail != "injection detection" {
		t.Fatalf("record = %+v, want the refusal recorded", record)
	}
}
