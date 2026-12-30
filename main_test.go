package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testDNSQuery(id byte) []byte {
	return []byte{
		id, 0x34, 0x01, 0x00,
		0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e',
		0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
	}
}

func testDNSResponse(query []byte) []byte {
	return []byte{
		query[0], query[1], 0x81, 0x80,
		0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e',
		0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
		0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01,
		0x00, 0x00, 0x00, 0x3c, 0x00, 0x04, 1, 2, 3, 4,
	}
}

func checkLimiterAt(l *limiter, ip string, now time.Time) (limitResult, time.Duration) {
	return l.checkWithClock(ip, func() time.Time { return now })
}

func checkLimiter(l *limiter, ip string, now time.Time) limitResult {
	result, _ := checkLimiterAt(l, ip, now)
	return result
}

func testServer(t *testing.T, backend func(http.ResponseWriter, *http.Request)) (*server, func()) {
	t.Helper()
	backendSrv := httptest.NewServer(http.HandlerFunc(backend))
	cleanup := func() { backendSrv.Close() }
	return &server{
		client:      backendSrv.Client(),
		backendURL:  backendSrv.URL,
		backendAddr: "127.0.0.1:1",
		limiter:     newLimiter(defaultRate, defaultWindow, 1024),
		concurrent:  make(chan struct{}, defaultMaxConcurrent),
	}, cleanup
}

func postDoH(s *server, query []byte, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader(query))
	req.Header.Set("Content-Type", "application/dns-message")
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	return rec
}

type trackingBody struct {
	read bool
}

func (b *trackingBody) Read(_ []byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

func (b *trackingBody) Close() error {
	return nil
}

func TestGatewayHTTPTimeoutsCoverRequestAndShutdownBudgets(t *testing.T) {
	srv := newGatewayHTTPServer(":8080", http.NotFoundHandler())
	if srv.ReadTimeout != httpReadTimeout {
		t.Fatalf("HTTP ReadTimeout=%v; want %v", srv.ReadTimeout, httpReadTimeout)
	}
	minimumWriteTimeout := srv.ReadTimeout + backendRequestTimeout
	if srv.WriteTimeout < minimumWriteTimeout {
		t.Fatalf("HTTP WriteTimeout=%v; want at least ReadTimeout + backend deadline (%v)", srv.WriteTimeout, minimumWriteTimeout)
	}
	if srv.WriteTimeout != httpWriteTimeout {
		t.Fatalf("HTTP WriteTimeout=%v; want configured budget %v", srv.WriteTimeout, httpWriteTimeout)
	}
	if httpShutdownTimeout < srv.WriteTimeout {
		t.Fatalf("HTTP shutdown grace=%v; want at least the write budget %v", httpShutdownTimeout, srv.WriteTimeout)
	}
	if httpShutdownTimeout != httpWriteTimeout+time.Second {
		t.Fatalf("HTTP shutdown grace=%v; want write budget plus 1s drain margin (%v)", httpShutdownTimeout, httpWriteTimeout+time.Second)
	}
}

func TestLimiterTimestampUsesMonotonicElapsedTime(t *testing.T) {
	start := time.Now()
	end := start.Add(30 * time.Second)
	if got := limiterTimestamp(end) - limiterTimestamp(start); got != int64(30*time.Second) {
		t.Fatalf("30-second monotonic interval=%v; want %v", time.Duration(got), 30*time.Second)
	}
}

func TestLimiterAllows99ThenRejects100thImmediateRequest(t *testing.T) {
	l := newLimiter(99, 60*time.Second, 1024)
	now := time.Unix(1_000_000, 0)
	for i := 0; i < 99; i++ {
		if got := checkLimiter(l, "203.0.113.10", now); got != limitAllowed {
			t.Fatalf("request %d got %v; want first 99 requests allowed", i+1, got)
		}
	}
	if got := checkLimiter(l, "203.0.113.10", now); got != limitRateLimited {
		t.Fatalf("100th immediate request got %v; want rate limiting", got)
	}
}

func TestLimiterSeparatesClientIPs(t *testing.T) {
	l := newLimiter(99, 60*time.Second, 1024)
	now := time.Unix(1_000_000, 0)
	for i := 0; i < 99; i++ {
		_ = checkLimiter(l, "203.0.113.10", now)
	}
	if got := checkLimiter(l, "198.51.100.20", now); got != limitAllowed {
		t.Fatalf("second client IP got %v; want allowed", got)
	}
}

func TestLimiterConcurrentAccessIsBoundedPerClient(t *testing.T) {
	l := newLimiter(99, 60*time.Second, 1024)
	const goroutines = 32
	const attempts = 8
	results := make(chan limitResult, goroutines*attempts)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < attempts; j++ {
				result, _ := l.check("203.0.113.10")
				results <- result
			}
		}()
	}
	wg.Wait()
	close(results)
	allowed := 0
	for res := range results {
		if res == limitAllowed {
			allowed++
		} else if res != limitRateLimited {
			t.Fatalf("unexpected limiter result %v; want allowed or rate limited", res)
		}
	}
	if allowed != 99 {
		t.Fatalf("concurrent limiter allowed %d requests; want exactly 99", allowed)
	}
}

func TestLimiterAllocatesClientMapLazily(t *testing.T) {
	l := newLimiter(defaultRate, defaultWindow, 1024)
	if l.clients != nil {
		t.Fatal("limiter client map was allocated eagerly")
	}
	now := time.Unix(1_000_000, 0)
	if got := checkLimiter(l, "203.0.113.10", now); got != limitAllowed {
		t.Fatalf("first request got %v; want allowed", got)
	}
	if l.clients == nil {
		t.Fatal("limiter client map was not allocated on first request")
	}
}

func TestLimiterSlidingWindowAdmitsRequestsAgainAfterWindowSlides(t *testing.T) {
	l := newLimiter(99, 60*time.Second, 1024)
	start := time.Unix(2_000_000, 0)
	for i := 0; i < 99; i++ {
		if got := checkLimiter(l, "203.0.113.10", start); got != limitAllowed {
			t.Fatalf("request %d got %v; want first 99 requests allowed", i+1, got)
		}
	}
	if got := checkLimiter(l, "203.0.113.10", start.Add(30*time.Second)); got != limitRateLimited {
		t.Fatalf("request inside the window got %v; want rate limited", got)
	}
	if got := checkLimiter(l, "203.0.113.10", start.Add(60*time.Second)); got != limitAllowed {
		t.Fatalf("request after the window slid got %v; want allowed", got)
	}
}

func TestLimiterRejectsOnlyExpiredRequestsOutsideWindow(t *testing.T) {
	l := newLimiter(2, 60*time.Second, 1024)
	start := time.Unix(3_000_000, 0)
	if got := checkLimiter(l, "203.0.113.10", start); got != limitAllowed {
		t.Fatalf("first request got %v; want allowed", got)
	}
	if got := checkLimiter(l, "203.0.113.10", start.Add(30*time.Second)); got != limitAllowed {
		t.Fatalf("second request got %v; want allowed", got)
	}
	if got := checkLimiter(l, "203.0.113.10", start.Add(60*time.Second)); got != limitAllowed {
		t.Fatalf("request after one timestamp expired got %v; want allowed", got)
	}
	if got := checkLimiter(l, "203.0.113.10", start.Add(60*time.Second)); got != limitRateLimited {
		t.Fatalf("request with both timestamps in window got %v; want rate limited", got)
	}
}

func TestLimiterRetryAfterReflectsOldestTimestamp(t *testing.T) {
	l := newLimiter(2, 60*time.Second, 1024)
	start := time.Unix(4_000_000, 0)
	checkLimiter(l, "203.0.113.10", start)
	checkLimiter(l, "203.0.113.10", start.Add(30*time.Second))
	now := start.Add(31 * time.Second)
	got, retryAfter := checkLimiterAt(l, "203.0.113.10", now)
	if got != limitRateLimited {
		t.Fatalf("third request got %v; want rate limited", got)
	}
	if retryAfter != 29*time.Second {
		t.Fatalf("retryAfter=%v; want 29s until the oldest request leaves the window", retryAfter)
	}
	if got, retryAfter := checkLimiterAt(l, "198.51.100.99", now); got != limitAllowed || retryAfter != 0 {
		t.Fatalf("unknown client's first request=(%v, %v); want (allowed, 0)", got, retryAfter)
	}
}

func TestLimiterRetryAfterFindsOldestTimestampWhenOutOfOrder(t *testing.T) {
	l := newLimiter(2, 60*time.Second, 1024)
	start := time.Unix(4_100_000, 0)
	// Simulate goroutines acquiring the limiter lock in an order different
	// from when each captured its timestamp.
	if got := checkLimiter(l, "203.0.113.10", start.Add(30*time.Second)); got != limitAllowed {
		t.Fatalf("first processed request got %v; want allowed", got)
	}
	if got := checkLimiter(l, "203.0.113.10", start); got != limitAllowed {
		t.Fatalf("older timestamp got %v; want allowed", got)
	}
	now := start.Add(31 * time.Second)
	got, retryAfter := checkLimiterAt(l, "203.0.113.10", now)
	if got != limitRateLimited {
		t.Fatalf("third request got %v; want rate limited", got)
	}
	if retryAfter != 29*time.Second {
		t.Fatalf("retryAfter=%v; want 29s from the oldest timestamp", retryAfter)
	}
	state := l.clients["203.0.113.10"]
	if len(state.times) != 2 || state.times[0] != limiterTimestamp(start) || state.times[1] != limiterTimestamp(start.Add(30*time.Second)) {
		t.Fatalf("out-of-order timestamps were not kept sorted: %v", state.times)
	}
}

func TestLimiterCapsRetryAfterToWindowForOutOfOrderTimestamp(t *testing.T) {
	l := newLimiter(1, time.Minute, 1024)
	start := time.Unix(4_150_000, 0)
	if got := checkLimiter(l, "203.0.113.10", start.Add(30*time.Second)); got != limitAllowed {
		t.Fatalf("later timestamp got %v; want allowed", got)
	}
	got, retryAfter := checkLimiterAt(l, "203.0.113.10", start)
	if got != limitRateLimited {
		t.Fatalf("older timestamp got %v; want rate limited", got)
	}
	if retryAfter != time.Minute {
		t.Fatalf("retryAfter=%v; want it capped at the 60s window", retryAfter)
	}
	if got := retryAfterSeconds(retryAfter); got != 60 {
		t.Fatalf("Retry-After header seconds=%d; want 60", got)
	}
	if got := retryAfterDuration(limiterTimestamp(start.Add(30*time.Second)), limiterTimestamp(start), time.Minute); got != time.Minute {
		t.Fatalf("future timestamp retryAfter=%v; want defensive 60s cap", got)
	}
}

func TestLimiterEvictionTreatsEpochTimestampAsReal(t *testing.T) {
	l := newLimiter(1, time.Minute, 1)
	now := time.Unix(0, 0)
	if got := checkLimiter(l, "198.51.100.1", now); got != limitAllowed {
		t.Fatalf("request at the Unix epoch got %v; want allowed", got)
	}
	// Just inside the idle TTL the epoch timestamp must still count as live.
	l.mu.Lock()
	l.evictStaleLocked(now.Add(clientIdleTTL - time.Second))
	l.mu.Unlock()
	if _, ok := l.clients["198.51.100.1"]; !ok {
		t.Fatal("epoch client was evicted before the idle TTL elapsed")
	}
	l.mu.Lock()
	l.evictStaleLocked(now.Add(clientIdleTTL + time.Second))
	l.mu.Unlock()
	if _, ok := l.clients["198.51.100.1"]; ok {
		t.Fatal("epoch client was not evicted after the idle TTL elapsed")
	}
}

func TestRetryAfterSecondsRoundsUpAndClamps(t *testing.T) {
	cases := map[time.Duration]int{
		-time.Second:            1,
		0:                       1,
		500 * time.Millisecond:  1,
		time.Second:             1,
		1500 * time.Millisecond: 2,
		60 * time.Second:        60,
	}
	for d, want := range cases {
		if got := retryAfterSeconds(d); got != want {
			t.Fatalf("retryAfterSeconds(%v)=%d; want %d", d, got, want)
		}
	}
}

func TestRetryAfterDurationTreatsEpochOldestTimestampAsReal(t *testing.T) {
	now := time.Unix(0, 0)
	if got := retryAfterDuration(limiterTimestamp(now), limiterTimestamp(now), time.Minute); got != time.Minute {
		t.Fatalf("retryAfterDuration(epoch, epoch, 1m)=%v; want 1m", got)
	}
}

func TestLimiterThrottlesEvictionScans(t *testing.T) {
	l := newLimiter(1, time.Minute, 1)
	now := time.Unix(6_000_000, 0)
	stale := now.Add(-clientIdleTTL - time.Second)
	l.clients = map[string]*clientState{
		"198.51.100.1": {times: []int64{limiterTimestamp(stale)}},
	}
	l.lastEvict = now
	if got := checkLimiter(l, "198.51.100.2", now.Add(500*time.Millisecond)); got != limitCapacity {
		t.Fatalf("check inside the eviction interval got %v; want limitCapacity (scan throttled)", got)
	}
	if got := checkLimiter(l, "198.51.100.2", now.Add(evictInterval)); got != limitAllowed {
		t.Fatalf("check after the eviction interval got %v; want allowed after stale-state eviction", got)
	}
}

func TestLogGateSuppressesBurstsAndReportsCount(t *testing.T) {
	var g logGate
	t0 := time.Unix(5_000_000, 0)
	if n, ok := g.allow(t0); !ok || n != 0 {
		t.Fatalf("first message: ok=%v suppressed=%d; want allowed with 0 suppressed", ok, n)
	}
	if _, ok := g.allow(t0.Add(time.Second)); ok {
		t.Fatal("message inside the interval was allowed")
	}
	if _, ok := g.allow(t0.Add(2 * time.Second)); ok {
		t.Fatal("second message inside the interval was allowed")
	}
	if n, ok := g.allow(t0.Add(logInterval)); !ok || n != 2 {
		t.Fatalf("message after the interval: ok=%v suppressed=%d; want allowed with 2 suppressed", ok, n)
	}
}

func TestLimiterDoesNotEvictLiveStateAtCapacity(t *testing.T) {
	l := newLimiter(1, time.Minute, 2)
	now := time.Now()
	if got := checkLimiter(l, "198.51.100.1", now); got != limitAllowed {
		t.Fatalf("first client got %v; want allowed", got)
	}
	if got := checkLimiter(l, "198.51.100.2", now); got != limitAllowed {
		t.Fatalf("second client got %v; want allowed", got)
	}
	if got := checkLimiter(l, "198.51.100.3", now); got != limitCapacity {
		t.Fatalf("new client at capacity got %v; want limitCapacity", got)
	}
	if got := checkLimiter(l, "198.51.100.1", now); got != limitRateLimited {
		t.Fatalf("existing client got %v; want limitRateLimited (state must not be split or reset)", got)
	}
}

func TestLimiterEvictsStaleStateAtCapacity(t *testing.T) {
	l := newLimiter(1, time.Minute, 2)
	now := time.Now()
	stale := now.Add(-clientIdleTTL - time.Second)
	l.clients = map[string]*clientState{
		"198.51.100.1": {times: []int64{limiterTimestamp(stale)}},
		"198.51.100.2": {times: []int64{limiterTimestamp(now)}},
	}
	if got := checkLimiter(l, "198.51.100.3", now); got != limitAllowed {
		t.Fatalf("new client got %v; want allowed after stale-state eviction", got)
	}
	if _, ok := l.clients["198.51.100.1"]; ok {
		t.Fatal("stale client state was not evicted")
	}
	if _, ok := l.clients["198.51.100.2"]; !ok {
		t.Fatal("live client state was incorrectly evicted")
	}
}

func TestValidateDNSMessage(t *testing.T) {
	query := testDNSQuery(0x12)
	if err := validateDNSMessage(query, false); err != nil {
		t.Fatalf("valid query rejected: %v", err)
	}
	response := testDNSResponse(query)
	if err := validateDNSMessage(response, true); err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	cases := []struct {
		name string
		msg  []byte
		rr   bool
	}{
		{"too short", []byte{0, 1}, false},
		{"query with QR set", func() []byte { b := append([]byte(nil), query...); b[2] |= 0x80; return b }(), false},
		{"response with QR clear", func() []byte { b := append([]byte(nil), response...); b[2] &^= 0x80; return b }(), true},
		{"query with no question", func() []byte { b := append([]byte(nil), query...); b[4], b[5] = 0, 0; return b }(), false},
		{"trailing bytes", append(append([]byte(nil), query...), 0xff), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDNSMessage(tc.msg, tc.rr); err == nil {
				t.Fatal("invalid DNS message was accepted")
			}
		})
	}
}

func TestValidateDNSMessageRejectsCompressionPointerIntoHeader(t *testing.T) {
	message := append([]byte{
		0x12, 0x34, 0x01, 0x00,
		0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}, 0xc0, 0x02, 0x00, 0x01, 0x00, 0x01)
	if err := validateDNSMessage(message, false); err == nil {
		t.Fatal("compression pointer into DNS header was accepted")
	}
}

func TestValidateDNSMessageRejectsImpossibleSectionCounts(t *testing.T) {
	message := testDNSQuery(0x13)
	message[6], message[7] = 0xff, 0xff
	if err := validateDNSMessage(message, false); err == nil {
		t.Fatal("impossible section counts were accepted")
	}
}

func TestValidateDNSMessageRequiresExactlyOneQuestion(t *testing.T) {
	query := testDNSQuery(0x14)
	question := append([]byte(nil), query[12:]...)
	query = append(query, question...)
	query[4], query[5] = 0, 2
	if err := validateDNSMessage(query, false); err == nil {
		t.Fatal("query with multiple questions was accepted")
	}
	response := testDNSResponse(testDNSQuery(0x15))
	response = append(response, question...)
	response[4], response[5] = 0, 2
	if err := validateDNSMessage(response, true); err == nil {
		t.Fatal("response with multiple questions was accepted")
	}
}

func testDNSResponseWithAnswerRecords(count int) []byte {
	message := []byte{
		0x12, 0x34, 0x81, 0x80,
		0x00, 0x01, byte(count >> 8), byte(count),
		0x00, 0x00, 0x00, 0x00,
	}
	// Use the minimum-size root question so the record-count boundary also
	// proves the largest possible message that fits maxDNSBody.
	message = append(message, 0x00, 0x00, 0x01, 0x00, 0x01)
	for i := 0; i < count; i++ {
		message = append(message,
			0x00,
			0x00, 0x01, 0x00, 0x01,
			0x00, 0x00, 0x00, 0x00,
			0x00, 0x00,
		)
	}
	return message
}

func TestValidateDNSMessageEnforcesResourceRecordCeiling(t *testing.T) {
	withinLimit := testDNSResponseWithAnswerRecords(maxDNSResourceRecords)
	if len(withinLimit) > maxDNSBody {
		t.Fatalf("boundary test message length=%d; maximum is %d", len(withinLimit), maxDNSBody)
	}
	if err := validateDNSMessage(withinLimit, true); err != nil {
		t.Fatalf("response with %d records rejected: %v", maxDNSResourceRecords, err)
	}
	overLimit := testDNSResponseWithAnswerRecords(maxDNSResourceRecords + 1)
	if err := validateDNSMessage(overLimit, true); err == nil {
		t.Fatalf("response with %d records was accepted", maxDNSResourceRecords+1)
	}
}

func TestValidateDNSMessageRejectsExpandedCompressedNameOver255Bytes(t *testing.T) {
	longName := make([]byte, 0, 253)
	for _, labelLen := range []int{63, 63, 63, 59} {
		longName = append(longName, byte(labelLen))
		longName = append(longName, bytes.Repeat([]byte{'a'}, labelLen)...)
	}
	longName = append(longName, 0)
	if len(longName) != 253 {
		t.Fatalf("unexpected long name length=%d; want 253", len(longName))
	}
	// A response with one question (the 253-byte name) and one answer whose
	// owner name is either a bare pointer back to the question name (253
	// bytes expanded, valid) or "www" plus that pointer (257 bytes expanded,
	// too long). The control case proves the rejection comes from the name
	// length limit and not from some other malformed field.
	build := func(owner []byte) []byte {
		message := []byte{
			0x12, 0x34, 0x81, 0x80,
			0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		}
		message = append(message, longName...)
		message = append(message, 0x00, 0x01, 0x00, 0x01)
		message = append(message, owner...)
		return append(message, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x00)
	}
	if err := validateDNSMessage(build([]byte{0xc0, 0x0c}), true); err != nil {
		t.Fatalf("answer owner expanding to 253 bytes rejected: %v", err)
	}
	if err := validateDNSMessage(build([]byte{0x03, 'w', 'w', 'w', 0xc0, 0x0c}), true); err == nil {
		t.Fatal("expanded compressed DNS name over 255 bytes was accepted")
	}
}

func TestWalkDNSNameCanonicalRejectsOutOfBoundsOffset(t *testing.T) {
	message := testDNSQuery(0x17)
	for _, offset := range []int{-1, len(message), len(message) + 5} {
		var canonical []byte
		if _, err := walkDNSName(message, offset, &canonical); err == nil {
			t.Fatalf("walkDNSName accepted out-of-bounds offset %d", offset)
		}
	}
	canonical := make([]byte, 0, maxDNSNameLength)
	end, err := walkDNSName(message, 12, &canonical)
	want := []byte{7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0}
	if err != nil || !bytes.Equal(canonical, want) || end != 25 {
		t.Fatalf("walkDNSName=%v,%d,%v; want %v,25,nil", canonical, end, err, want)
	}
}

func TestDNSQuestionEqual(t *testing.T) {
	query := testDNSQuery(0x81)
	response := testDNSResponse(query)
	if !dnsQuestionEqual(query, response) {
		t.Fatal("matching question sections reported as different")
	}
	mismatchName := append([]byte(nil), response...)
	mismatchName[13] = 'x'
	if dnsQuestionEqual(query, mismatchName) {
		t.Fatal("response with different question name was accepted")
	}
	mismatchType := append([]byte(nil), response...)
	mismatchType[25], mismatchType[26] = 0x00, 0x02
	if dnsQuestionEqual(query, mismatchType) {
		t.Fatal("response with different question QTYPE was accepted")
	}
	if dnsQuestionEqual(query, query[:20]) {
		t.Fatal("truncated response question was accepted")
	}
}

func TestDNSQuestionEqualPreservesLabelBoundaries(t *testing.T) {
	// A single label containing a dot is not equivalent to two labels, even
	// though rendering both names with dots would produce the same string.
	query := []byte{
		0x12, 0x34, 0x01, 0x00,
		0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x03, 'a', '.', 'b', 0x00, 0x00, 0x01, 0x00, 0x01,
	}
	response := []byte{
		0x12, 0x34, 0x81, 0x80,
		0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x01, 'a', 0x01, 'b', 0x00, 0x00, 0x01, 0x00, 0x01,
	}
	if dnsQuestionEqual(query, response) {
		t.Fatal("different DNS label boundaries were treated as an identical question")
	}
}

func TestDNSQuestionEqualIsCaseInsensitive(t *testing.T) {
	query := testDNSQuery(0x71)
	response := testDNSResponse(query)
	response[13] = 'E'
	response[14] = 'X'
	response[15] = 'A'
	response[16] = 'M'
	response[17] = 'P'
	response[18] = 'L'
	response[19] = 'E'
	if !dnsQuestionEqual(query, response) {
		t.Fatal("case-only DNS question difference was rejected")
	}
}

func TestDoHPOSTForwardsValidatedWireMessage(t *testing.T) {
	query := testDNSQuery(0x21)
	response := testDNSResponse(query)
	gotMethod := ""
	gotUserAgent := ""
	var gotBody []byte
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotUserAgent = r.Header.Get("User-Agent")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/dns-message")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(response)
	})
	defer cleanup()
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status=%d; want 200, body=%q", rec.Code, rec.Body.String())
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("backend method=%q; want POST", gotMethod)
	}
	if want := "hagezi-doh/" + gatewayVersion; gotUserAgent != want {
		t.Fatalf("backend User-Agent=%q; want %q", gotUserAgent, want)
	}
	if !bytes.Equal(gotBody, query) {
		t.Fatalf("backend body differs from request")
	}
	if got := rec.Header().Get("Content-Type"); got != "application/dns-message" {
		t.Fatalf("response content type=%q; want application/dns-message", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), response) {
		t.Fatal("client response differs from backend DNS response")
	}
}

func TestDecodeDoHGETRejectsNonCanonicalBase64PaddingBits(t *testing.T) {
	// "Zg" canonically encodes "f"; "Zh" decodes to the same byte but has
	// non-zero unused trailing bits and must be rejected by the strict decoder.
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns=Zh", nil)
	if _, err := decodeDoHQuery(httptest.NewRecorder(), req); err != errInvalidDNSParameter {
		t.Fatalf("decodeDoHQuery error=%v; want %v for non-canonical base64url", err, errInvalidDNSParameter)
	}
}

func TestDecodeDoHGETDuplicateDNSParameterIsInvalidEvenWhenFirstIsEmpty(t *testing.T) {
	encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0x98))
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns=&dns="+encoded, nil)
	if _, err := decodeDoHQuery(httptest.NewRecorder(), req); err != errInvalidDNSParameter {
		t.Fatalf("decodeDoHQuery error=%v; want %v for a repeated dns parameter", err, errInvalidDNSParameter)
	}
}

func TestDoHGETDecodesAndNormalizesToPOST(t *testing.T) {
	query := testDNSQuery(0x31)
	response := testDNSResponse(query)
	gotMethod := ""
	var gotBody []byte
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/dns-message; charset=binary")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(response)
	})
	defer cleanup()
	encoded := base64.RawURLEncoding.EncodeToString(query)
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns="+encoded, nil)
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status=%d; want 200, body=%q", rec.Code, rec.Body.String())
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("backend method=%q; want POST", gotMethod)
	}
	if !bytes.Equal(gotBody, query) {
		t.Fatalf("decoded GET body differs from DNS query")
	}
}

func TestDoHGETRejectsDeclaredAndUnknownLengthBodies(t *testing.T) {
	encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0xA5))
	cases := []struct {
		name             string
		contentLength    int64
		transferEncoding []string
	}{
		{name: "declared content length", contentLength: 1},
		{name: "unknown length", contentLength: -1},
		{name: "chunked transfer", contentLength: -1, transferEncoding: []string{"chunked"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns="+encoded, nil)
			body := &trackingBody{}
			req.Body = body
			req.ContentLength = tc.contentLength
			req.TransferEncoding = tc.transferEncoding
			if _, err := decodeDoHQuery(httptest.NewRecorder(), req); !errors.Is(err, errUnexpectedBody) {
				t.Fatalf("decodeDoHQuery error=%v; want %v", err, errUnexpectedBody)
			}
			if body.read {
				t.Fatal("GET request body was read instead of rejected from its framing")
			}
		})
	}
}

func TestDoHOptionsRejectsRequestBody(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for OPTIONS")
	})
	defer cleanup()
	req := httptest.NewRequest(http.MethodOptions, "http://gateway.test/dns-query", nil)
	body := &trackingBody{}
	req.Body = body
	req.ContentLength = 1
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("OPTIONS with a body status=%d; want 400", rec.Code)
	}
	if body.read {
		t.Fatal("OPTIONS request body was read instead of rejected from its framing")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("OPTIONS error Access-Control-Allow-Origin=%q; want *", got)
	}
	if got := len(s.concurrent); got != 0 {
		t.Fatalf("OPTIONS with a body occupied %d DNS concurrency slot(s); want 0", got)
	}
}

type opaqueTestReader struct {
	io.Reader
}

func TestDoHBodylessMethodsRejectBodiesOverHTTP2(t *testing.T) {
	query := testDNSQuery(0xA6)
	encoded := base64.RawURLEncoding.EncodeToString(query)
	response := testDNSResponse(query)
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(response)
	})
	defer cleanup()

	gateway := httptest.NewUnstartedServer(s.routes())
	gateway.EnableHTTP2 = true
	gateway.StartTLS()
	defer gateway.Close()

	client := gateway.Client()
	cases := []struct {
		name   string
		method string
		body   io.Reader
		path   string
		want   int
	}{
		{name: "bodyless GET", method: http.MethodGet, path: "/dns-query?dns=" + encoded, want: http.StatusOK},
		{name: "GET with declared body", method: http.MethodGet, path: "/dns-query?dns=" + encoded, body: strings.NewReader("payload"), want: http.StatusBadRequest},
		{name: "GET with unknown-length body", method: http.MethodGet, path: "/dns-query?dns=" + encoded, body: opaqueTestReader{Reader: strings.NewReader("payload")}, want: http.StatusBadRequest},
		{name: "bodyless OPTIONS", method: http.MethodOptions, path: "/dns-query", want: http.StatusNoContent},
		{name: "OPTIONS with declared body", method: http.MethodOptions, path: "/dns-query", body: strings.NewReader("payload"), want: http.StatusBadRequest},
		{name: "OPTIONS with unknown-length body", method: http.MethodOptions, path: "/dns-query", body: opaqueTestReader{Reader: strings.NewReader("payload")}, want: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, gateway.URL+tc.path, tc.body)
			if err != nil {
				t.Fatalf("create HTTP/2 request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("send HTTP/2 request: %v", err)
			}
			_, readErr := io.Copy(io.Discard, resp.Body)
			closeErr := resp.Body.Close()
			if readErr != nil {
				t.Fatalf("read HTTP/2 response body: %v", readErr)
			}
			if closeErr != nil {
				t.Fatalf("close HTTP/2 response body: %v", closeErr)
			}
			if resp.ProtoMajor != 2 {
				t.Fatalf("request used %s; want HTTP/2", resp.Proto)
			}
			if resp.StatusCode != tc.want {
				t.Fatalf("HTTP/2 %s status=%d; want %d", tc.method, resp.StatusCode, tc.want)
			}
		})
	}
	if backendCalls != 1 {
		t.Fatalf("backend was called %d times; want only the bodyless GET", backendCalls)
	}
}

func TestDoHOptionsHandler(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for OPTIONS")
	})
	defer cleanup()
	req := httptest.NewRequest(http.MethodOptions, "http://gateway.test/dns-query", nil)
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status=%d; want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin=%q; want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, OPTIONS" {
		t.Fatalf("Access-Control-Allow-Methods=%q; want GET, POST, OPTIONS", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "accept, content-type" {
		t.Fatalf("Access-Control-Allow-Headers=%q; want accept, content-type", got)
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got != corsPreflightMaxAge {
		t.Fatalf("Access-Control-Max-Age=%q; want %s", got, corsPreflightMaxAge)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "Retry-After" {
		t.Fatalf("Access-Control-Expose-Headers=%q; want Retry-After", got)
	}
	if got := len(s.concurrent); got != 0 {
		t.Fatalf("OPTIONS preflight occupied %d DNS concurrency slot(s); want 0", got)
	}
}

func TestGatewayRejectsOtherPaths(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for unknown paths")
	})
	defer cleanup()
	mux := s.routes()
	for _, path := range []string{"/", "/foo", "/dns-query/extra", "/healthz/extra"} {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test"+path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d; want 404", path, rec.Code)
		}
	}
}

func TestNonCanonicalDoHPathRedirects(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for a non-canonical path")
	})
	defer cleanup()
	mux := s.routes()
	for _, path := range []string{"//dns-query", "/a/../dns-query"} {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test"+path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		// ServeMux redirects a cleaned path before routing. Its status is
		// 301 Moved Permanently; 307 is accepted as well so the assertion pins
		// the redirect itself, not one standard-library release's status code.
		if rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("GET %s status=%d; want a 301 or 307 redirect", path, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "/dns-query" {
			t.Fatalf("GET %s Location=%q; want /dns-query", path, got)
		}
	}
}

func TestDoHRateLimitExceeded(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(testDNSQuery(0x52)))
	})
	defer cleanup()
	s.limiter = newLimiter(2, time.Minute, 1024)
	query := testDNSQuery(0x52)
	if rec := postDoH(s, query, ""); rec.Code != http.StatusOK {
		t.Fatalf("first request status=%d; want 200", rec.Code)
	}
	if rec := postDoH(s, query, ""); rec.Code != http.StatusOK {
		t.Fatalf("second request status=%d; want 200", rec.Code)
	}
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request status=%d; want 429, body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("429 Access-Control-Allow-Origin=%q; want *", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "Retry-After" {
		t.Fatalf("429 Access-Control-Expose-Headers=%q; want Retry-After", got)
	}
	secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || secs < 1 || secs > 60 {
		t.Fatalf("Retry-After=%q; want a value from 1 through 60 seconds", rec.Header().Get("Retry-After"))
	}
	if backendCalls != 2 {
		t.Fatalf("backend was called %d times; want 2", backendCalls)
	}
}

func TestDoHCapacityReturns503(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(testDNSQuery(0x71)))
	})
	defer cleanup()
	s.limiter = newLimiter(defaultRate, defaultWindow, 1)
	query := testDNSQuery(0x71)
	if rec := postDoH(s, query, "192.0.2.1:4000"); rec.Code != http.StatusOK {
		t.Fatalf("first client status=%d; want 200", rec.Code)
	}
	rec := postDoH(s, query, "198.51.100.9:5555")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new client at capacity status=%d; want 503, body=%q", rec.Code, rec.Body.String())
	}
	if backendCalls != 1 {
		t.Fatalf("backend was called %d times; want 1", backendCalls)
	}
}

func TestDoHConcurrencyLimitReturns503(t *testing.T) {
	backendReached := make(chan struct{}, 1)
	release := make(chan struct{})
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		backendReached <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(body))
	})
	defer cleanup()
	s.concurrent = make(chan struct{}, 1)
	query := testDNSQuery(0x72)
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- postDoH(s, query, "") }()
	<-backendReached
	second := postDoH(s, query, "")
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second request status=%d; want 503, body=%q", second.Code, second.Body.String())
	}
	close(release)
	first := <-firstDone
	if first.Code != http.StatusOK {
		t.Fatalf("first request status=%d; want 200, body=%q", first.Code, first.Body.String())
	}
}

func TestDoHConcurrencyGateRejectsBeforeReadingBody(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be reached while the concurrency gate is full")
	})
	defer cleanup()
	for i := 0; i < cap(s.concurrent); i++ {
		s.concurrent <- struct{}{}
	}
	body := &trackingBody{}
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", nil)
	req.Body = body
	req.Header.Set("Content-Type", "application/dns-message")
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d; want 503", rec.Code)
	}
	if body.read {
		t.Fatal("request body was read while concurrency gate was full")
	}
}

func TestDoHRejectsInvalidInputBeforeBackend(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(testDNSQuery(0x41)))
	})
	defer cleanup()
	cases := []struct {
		name   string
		req    *http.Request
		status int
	}{
		{
			name:   "padded GET base64url",
			req:    httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns=Zg==", nil),
			status: http.StatusBadRequest,
		},
		{
			name:   "GET without dns parameter",
			req:    httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?x=1", nil),
			status: http.StatusBadRequest,
		},
		{
			name: "duplicate dns parameters",
			req: func() *http.Request {
				encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0x45))
				return httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns="+encoded+"&dns="+encoded, nil)
			}(),
			status: http.StatusBadRequest,
		},
		{
			name:   "malformed query escape",
			req:    httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns=%ZZ", nil),
			status: http.StatusBadRequest,
		},
		{
			name: "invalid POST content type",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader(testDNSQuery(0x42)))
				r.Header.Set("Content-Type", "text/plain")
				return r
			}(),
			status: http.StatusUnsupportedMediaType,
		},
		{
			name: "invalid DNS wire format",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader([]byte{1, 2, 3, 4}))
				r.Header.Set("Content-Type", "application/dns-message")
				return r
			}(),
			status: http.StatusBadRequest,
		},
		{
			name: "unsupported method",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodPut, "http://gateway.test/dns-query", bytes.NewReader(testDNSQuery(0x43)))
				r.Header.Set("Content-Type", "application/dns-message")
				return r
			}(),
			status: http.StatusMethodNotAllowed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.handleDoH(rec, tc.req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d; want %d, body=%q", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("error response Access-Control-Allow-Origin=%q; want *", got)
			}
		})
	}
	if backendCalls != 0 {
		t.Fatalf("backend was called %d times for rejected input; want 0", backendCalls)
	}
}

func TestDoHRejectsOversizedDeclaredPOSTWithoutReadingBody(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for an oversized declared body")
	})
	defer cleanup()
	body := &trackingBody{}
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", nil)
	req.Body = body
	req.ContentLength = maxDNSBody + 1
	req.Header.Set("Content-Type", "application/dns-message")
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d; want 413, body=%q", rec.Code, rec.Body.String())
	}
	if body.read {
		t.Fatal("oversized declared request body was read before rejection")
	}
}

func TestDoHRejectsOversizedPOST(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
	})
	defer cleanup()
	body := bytes.Repeat([]byte{0}, maxDNSBody+1)
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader(body))
	// Simulate a streaming/chunked request whose size is not declared up front,
	// so this covers MaxBytesReader rather than the Content-Length fast path.
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/dns-message")
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d; want 413", rec.Code)
	}
	if backendCalls != 0 {
		t.Fatalf("backend was called %d times for oversized input; want 0", backendCalls)
	}
}

func TestDoHRejectsInvalidUpstreamResponse(t *testing.T) {
	query := testDNSQuery(0x51)
	cases := []struct {
		name   string
		status int
		ct     string
		body   []byte
	}{
		{"bad status", http.StatusInternalServerError, "application/dns-message", testDNSResponse(query)},
		{"bad content type", http.StatusOK, "text/plain", testDNSResponse(query)},
		{"bad wire format", http.StatusOK, "application/dns-message", []byte{1, 2, 3, 4}},
		{"transaction id mismatch", http.StatusOK, "application/dns-message", func() []byte {
			b := testDNSResponse(query)
			b[0]++
			return b
		}()},
		{"opcode mismatch", http.StatusOK, "application/dns-message", func() []byte {
			b := testDNSResponse(query)
			b[2] |= 0x08
			return b
		}()},
		{"recursion-desired mismatch", http.StatusOK, "application/dns-message", func() []byte {
			b := testDNSResponse(query)
			b[2] &^= 0x01
			return b
		}()},
		{"question mismatch", http.StatusOK, "application/dns-message", func() []byte {
			b := testDNSResponse(query)
			b[13] = 'x'
			return b
		}()},
		{"oversized body", http.StatusOK, "application/dns-message", append(testDNSResponse(query), bytes.Repeat([]byte{0}, maxDNSBody)...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			})
			defer cleanup()
			rec := postDoH(s, query, "")
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status=%d; want 502, body=%q", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("502 Access-Control-Allow-Origin=%q; want *", got)
			}
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type timeoutReadCloser struct{}

func (timeoutReadCloser) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }
func (timeoutReadCloser) Close() error             { return nil }

func TestDoHUpstreamBodyTimeoutReturns504(t *testing.T) {
	query := testDNSQuery(0x66)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the custom transport must handle this request")
	})
	defer cleanup()
	s.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
			Body:          timeoutReadCloser{},
			ContentLength: -1,
			Request:       r,
		}, nil
	})}

	rec := postDoH(s, query, "")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status=%d; want 504 for upstream response-body timeout, body=%q", rec.Code, rec.Body.String())
	}
}

func TestDoHUnexpectedUpstreamCancellationReturns502(t *testing.T) {
	query := testDNSQuery(0x67)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the custom transport must handle this request")
	})
	defer cleanup()
	s.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Context().Err() != nil {
			t.Errorf("request context unexpectedly canceled before RoundTrip: %v", r.Context().Err())
		}
		return nil, context.Canceled
	})}

	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502 for an upstream cancellation while the client request is active, body=%q", rec.Code, rec.Body.String())
	}
}

func TestDoHUpstreamTimeoutReturns504(t *testing.T) {
	query := testDNSQuery(0x64)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(query))
	})
	defer cleanup()
	s.client = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}}
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status=%d; want 504, body=%q", rec.Code, rec.Body.String())
	}
}

// A non-timeout transport error that arrives after the gateway's own 3-second
// deadline has passed is the deadline's doing, so it must map to 504 on the
// request path just as it already did on the body-read path.
func TestDoHRequestFailureAfterGatewayDeadlineReturns504(t *testing.T) {
	query := testDNSQuery(0x68)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the custom transport must handle this request")
	})
	defer cleanup()
	s.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, errors.New("connection reset by peer")
	})}
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status=%d; want 504 for a failure after the gateway deadline, body=%q", rec.Code, rec.Body.String())
	}
}

func TestDoHUpstreamConnectionFailureReturns502(t *testing.T) {
	query := testDNSQuery(0x65)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called")
	})
	defer cleanup()
	s.backendURL = "http://127.0.0.1:1/dns-query"
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502, body=%q", rec.Code, rec.Body.String())
	}
}

func TestDoHRejectsOversizedDeclaredUpstreamContentLength(t *testing.T) {
	query := testDNSQuery(0x63)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		w.Header().Set("Content-Length", strconv.Itoa(maxDNSBody+1))
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502", rec.Code)
	}
}

func TestDoHRejectsOversizedUpstreamHeaders(t *testing.T) {
	query := testDNSQuery(0x62)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Huge", string(bytes.Repeat([]byte{'x'}, maxHeaderBytes+1024)))
		w.Header().Set("Content-Type", "application/dns-message")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(testDNSResponse(query))
	})
	defer cleanup()
	transport := &http.Transport{MaxResponseHeaderBytes: maxHeaderBytes}
	s.client = &http.Client{Transport: transport}
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502", rec.Code)
	}
}

func TestDoHDoesNotFollowBackendRedirects(t *testing.T) {
	query := testDNSQuery(0x61)
	called := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		called++
		http.Redirect(w, r, "/unexpected", http.StatusFound)
	})
	defer cleanup()
	transport := &http.Transport{
		MaxIdleConns:           4,
		MaxIdleConnsPerHost:    4,
		MaxConnsPerHost:        4,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	s.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502", rec.Code)
	}
	if called != 1 {
		t.Fatalf("backend was called %d times; want exactly 1", called)
	}
}

func TestGatewayHealthReadyWhenBackendListenerAccepts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := &server{backendAddr: ln.Addr().String()}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	rec := httptest.NewRecorder()
	s.health(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status=%d; want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "ok" {
		t.Fatalf("health body=%q; want ok", got)
	}
}

func TestGatewayHealthRejectsRequestBody(t *testing.T) {
	s := &server{backendAddr: "127.0.0.1:1", healthLimiter: newLimiter(1, time.Minute, 1)}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	body := &trackingBody{}
	req.Body = body
	req.ContentLength = 1
	rec := httptest.NewRecorder()
	s.health(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("health request with a body status=%d; want 400", rec.Code)
	}
	if body.read {
		t.Fatal("health request body was read instead of rejected from its framing")
	}
	if s.healthLimiter.clients != nil {
		t.Fatal("health request with a body consumed a rate-limit state")
	}
}

func TestGatewayHealthRequiresBackend(t *testing.T) {
	s := &server{backendAddr: "127.0.0.1:1"}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	rec := httptest.NewRecorder()
	s.health(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("health status=%d; want 503", rec.Code)
	}
}

func TestGatewayHealthProbeIsCached(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := &server{backendAddr: ln.Addr().String()}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	rec := httptest.NewRecorder()
	s.health(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first health status=%d; want 200", rec.Code)
	}
	_ = ln.Close()
	rec = httptest.NewRecorder()
	s.health(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cached health status=%d; want 200", rec.Code)
	}
}

func TestForwardedIdentityUsesFirstValidForwardedAddress(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7, unknown, 203.0.113.9")
	if got := forwardedIdentity(req); got != "198.51.100.7" {
		t.Fatalf("forwardedIdentity=%q; want 198.51.100.7", got)
	}
}

func TestForwardedIdentityUsesFirstAcrossMultipleForwardedHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	// The trusted proxy is expected to sanitize/overwrite X-Forwarded-For.
	// The first forwarded address is treated as the client identity.
	req.Header.Add("X-Forwarded-For", "198.51.100.7")
	req.Header.Add("X-Forwarded-For", "203.0.113.9")
	if got := forwardedIdentity(req); got != "198.51.100.7" {
		t.Fatalf("forwardedIdentity=%q; want 198.51.100.7", got)
	}
}

func TestForwardedIdentityPrefersCloudflareConnectingIP(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("CF-Connecting-IP", "198.51.100.8")
	req.Header.Set("X-Forwarded-For", "198.51.100.7, 203.0.113.9")
	if got := forwardedIdentity(req); got != "198.51.100.8" {
		t.Fatalf("forwardedIdentity=%q; want 198.51.100.8", got)
	}
}

func TestIdentityIPNormalizesZonesAndIPv4MappedAddresses(t *testing.T) {
	cases := map[string]string{
		"[fe80::1%eth0]":       "fe80::1",
		"::ffff:192.0.2.10":    "192.0.2.10",
		"2001:0DB8:0000::0001": "2001:db8::1",
	}
	for input, want := range cases {
		if got := identityIP(input); got != want {
			t.Errorf("identityIP(%q)=%q; want %q", input, got, want)
		}
	}
	for _, input := range []string{
		"", "not-an-ip", "192.0.2.1:443",
		"[198.51.100.7", "198.51.100.7]", "[[198.51.100.7]]",
		"[ 198.51.100.7 ]",
	} {
		if got := identityIP(input); got != "" {
			t.Errorf("identityIP(%q)=%q; want empty", input, got)
		}
	}
}

func TestClientIPNormalizesIPv6(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "[2001:0db8:0000:0000:0000:0000:0000:0001]:443"
	if got := clientIP(req); got != "2001:db8::1" {
		t.Fatalf("clientIP=%q; want 2001:db8::1", got)
	}
	req.Header.Set("X-Forwarded-For", "2001:0DB8:0000::0002")
	if got := forwardedIdentity(req); got != "2001:db8::2" {
		t.Fatalf("forwardedIdentity=%q; want 2001:db8::2", got)
	}
	req.RemoteAddr = "[fe80::1%eth0]:443"
	if got := clientIP(req); got != "fe80::1" {
		t.Fatalf("clientIP with IPv6 zone=%q; want fe80::1", got)
	}
	if got := limiterKey(clientIP(req), 64); got != "fe80::/64" {
		t.Fatalf("limiterKey with IPv6 zone=%q; want fe80::/64", got)
	}
}

func TestClientIPIgnoresForwardedHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(req); got != "192.0.2.10" {
		t.Fatalf("clientIP=%q; want remote peer address", got)
	}
}

func TestParseEnvIntRejectsUnsafeValues(t *testing.T) {
	cases := []struct {
		name  string
		value string
		def   int
		max   int
		want  int
	}{
		{"valid", "12", 99, 256, 12},
		{"empty", "", 99, 256, 99},
		{"invalid", "abc", 99, 256, 99},
		{"zero", "0", 99, 256, 99},
		{"negative", "-1", 99, 256, 99},
		{"above cap", "257", 99, 256, 99},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_INT", tc.value)
			if got := parseEnvInt("TEST_INT", tc.def, tc.max); got != tc.want {
				t.Fatalf("parseEnvInt(%q, %d, %d)=%d; want %d", tc.value, tc.def, tc.max, got, tc.want)
			}
		})
	}
}

func TestParseEnvBoolFallsBackOnInvalidValues(t *testing.T) {
	cases := []struct {
		name  string
		value string
		def   bool
		want  bool
	}{
		{"true", "true", false, true},
		{"false", "false", true, false},
		{"mixed-case true", "TrUe", false, true},
		{"mixed-case false", "FaLsE", true, false},
		{"invalid", "yes", false, false},
		{"invalid with true default", "maybe", true, true},
		{"empty uses default", "", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_BOOL", tc.value)
			if got := parseEnvBool("TEST_BOOL", tc.def); got != tc.want {
				t.Fatalf("parseEnvBool(%q, %v)=%v; want %v", tc.value, tc.def, got, tc.want)
			}
		})
	}
}

func TestValidContentType(t *testing.T) {
	cases := map[string]bool{
		"application/dns-message":                 true,
		"application/dns-message; charset=binary": true,
		"Application/DNS-Message; charset=binary": true,
		"text/plain": false,
		"application/dns-message; invalid parameter": false,
	}
	for value, want := range cases {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			if got := validContentType(value); got != want {
				t.Fatalf("validContentType(%q)=%v; want %v", value, got, want)
			}
		})
	}
}

func TestDoHInvalidRequestsDoNotConsumeRateBudget(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(testDNSQuery(0x91)))
	})
	defer cleanup()
	s.limiter = newLimiter(2, time.Minute, 1024)
	query := testDNSQuery(0x91)
	if rec := postDoH(s, query, ""); rec.Code != http.StatusOK {
		t.Fatalf("first valid request status=%d; want 200", rec.Code)
	}
	badReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader([]byte{1, 2, 3, 4}))
	badReq.Header.Set("Content-Type", "application/dns-message")
	rec := httptest.NewRecorder()
	s.handleDoH(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid request status=%d; want 400", rec.Code)
	}
	// The rejected request must not have charged the client's window.
	if rec := postDoH(s, query, ""); rec.Code != http.StatusOK {
		t.Fatalf("second valid request status=%d; want 200 (invalid request consumed rate budget)", rec.Code)
	}
	if rec := postDoH(s, query, ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third valid request status=%d; want 429", rec.Code)
	}
	if backendCalls != 2 {
		t.Fatalf("backend called %d times; want 2", backendCalls)
	}
}

func TestLimiterKeepsPersistentlyRateLimitedClientAtCapacity(t *testing.T) {
	// A 10-minute window keeps the first timestamp live for the whole test.
	l := newLimiter(1, 10*time.Minute, 1)
	start := time.Unix(8_000_000, 0)
	if got := checkLimiter(l, "198.51.100.1", start); got != limitAllowed {
		t.Fatalf("first request got %v; want allowed", got)
	}
	last := start
	// Six 30s steps end 180s after the first request, beyond the default
	// 2-minute idle TTL. The window-aware TTL (10m) must keep the throttled
	// client's state, so a new client still sees limitCapacity.
	for i := 0; i < 6; i++ {
		last = last.Add(30 * time.Second)
		if got := checkLimiter(l, "198.51.100.1", last); got != limitRateLimited {
			t.Fatalf("follow-up request %d got %v; want rate limited", i+2, got)
		}
	}
	if got := checkLimiter(l, "198.51.100.2", last); got != limitCapacity {
		t.Fatalf("new client got %v; want limitCapacity", got)
	}
}

func TestDoHRejectsOversizedGETQueryStringBeforeParsing(t *testing.T) {
	backendCalls := 0
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
	})
	defer cleanup()
	encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0x92))
	// Valid dns= parameter, but the raw query string as a whole exceeds the
	// maximum legitimate size; it must be rejected as 413 without parsing
	// and without touching the backend.
	junk := strings.Repeat("x", len("dns=")+base64.RawURLEncoding.EncodedLen(maxDNSBody))
	rawQuery := "dns=" + encoded + "&pad=" + junk
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query", nil)
	req.URL.RawQuery = rawQuery
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d; want 413, body=%q", rec.Code, rec.Body.String())
	}
	if backendCalls != 0 {
		t.Fatalf("backend was called %d times; want 0", backendCalls)
	}
}

func TestDoHHeadRequestIsRejected(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend must not be called for HEAD")
	})
	defer cleanup()
	encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0x93))
	req := httptest.NewRequest(http.MethodHead, "http://gateway.test/dns-query?dns="+encoded, nil)
	rec := httptest.NewRecorder()
	s.handleDoH(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("HEAD status=%d; want 405, body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Allow"); got != "GET, POST, OPTIONS" {
		t.Fatalf("Allow=%q; want GET, POST, OPTIONS", got)
	}
}

type failingBody struct{}

func (failingBody) Read(_ []byte) (int, error) {
	return 0, errors.New("simulated mid-read failure")
}

func (failingBody) Close() error {
	return nil
}

func TestDecodeDoHPOSTBodyReadFailure(t *testing.T) {
	// A POST body reader that fails with a non-EOF, non-size-limit error
	// (e.g. a mid-read network error) must surface errFailedReadDNSBody,
	// which the handler maps to a 400 response.
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", failingBody{})
	req.Header.Set("Content-Type", "application/dns-message")
	if _, err := decodeDoHQuery(httptest.NewRecorder(), req); !errors.Is(err, errFailedReadDNSBody) {
		t.Fatalf("decodeDoHQuery error=%v; want %v for a failing POST body reader", err, errFailedReadDNSBody)
	}
}

func TestLimiterIdleTTLNeverShorterThanWindow(t *testing.T) {
	l := newLimiter(1, 5*time.Minute, 1)
	if l.idleTTL != 5*time.Minute {
		t.Fatalf("idleTTL=%v; want it raised to the 5m window", l.idleTTL)
	}
	if short := newLimiter(1, time.Minute, 1); short.idleTTL != clientIdleTTL {
		t.Fatalf("idleTTL=%v; want the %v default for a short window", short.idleTTL, clientIdleTTL)
	}
	start := time.Unix(9_000_000, 0)
	if got := checkLimiter(l, "198.51.100.1", start); got != limitAllowed {
		t.Fatalf("first request got %v; want allowed", got)
	}
	// Past the default idle TTL but still inside the window: the live
	// timestamp must survive eviction, so the budget cannot be reset.
	l.mu.Lock()
	l.evictStaleLocked(start.Add(clientIdleTTL + time.Second))
	l.mu.Unlock()
	if got := checkLimiter(l, "198.51.100.1", start.Add(clientIdleTTL+time.Second)); got != limitRateLimited {
		t.Fatalf("request got %v; want rate limited (state evicted while its window was live)", got)
	}
	// Once the window has fully elapsed since the last accepted request, the
	// idle state is reclaimable.
	l.mu.Lock()
	l.evictStaleLocked(start.Add(5*time.Minute + time.Second))
	l.mu.Unlock()
	if _, ok := l.clients["198.51.100.1"]; ok {
		t.Fatal("idle state was not evicted after the window elapsed")
	}
}

func TestDoHSuccessSetsContentLength(t *testing.T) {
	query := testDNSQuery(0x94)
	response := testDNSResponse(query)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(response)
	})
	defer cleanup()
	rec := postDoH(s, query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d; want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(response)) {
		t.Fatalf("Content-Length=%q; want %d", got, len(response))
	}
}

// slotProbeWriter records how many concurrency slots were still held at the
// moment the gateway started writing the response.
type slotProbeWriter struct {
	*httptest.ResponseRecorder
	s          *server
	heldAtSend int
}

func (w *slotProbeWriter) WriteHeader(code int) {
	w.heldAtSend = len(w.s.concurrent)
	w.ResponseRecorder.WriteHeader(code)
}

func TestDoHReleasesConcurrencySlotBeforeWritingResponse(t *testing.T) {
	query := testDNSQuery(0x95)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(testDNSResponse(query))
	})
	defer cleanup()
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/dns-query", bytes.NewReader(query))
	req.Header.Set("Content-Type", "application/dns-message")
	w := &slotProbeWriter{ResponseRecorder: httptest.NewRecorder(), s: s, heldAtSend: -1}
	s.handleDoH(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d; want 200", w.Code)
	}
	if w.heldAtSend != 0 {
		t.Fatalf("%d slot(s) still held when the response was written; want 0", w.heldAtSend)
	}
	if got := len(s.concurrent); got != 0 {
		t.Fatalf("%d slot(s) held after the handler returned; want 0", got)
	}
}

func TestDoHReleasesConcurrencySlotOnEveryEarlyReturn(t *testing.T) {
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	defer cleanup()
	for _, query := range [][]byte{{1, 2, 3, 4}, testDNSQuery(0x96)} {
		_ = postDoH(s, query, "")
		if got := len(s.concurrent); got != 0 {
			t.Fatalf("%d slot(s) leaked after a rejected request; want 0", got)
		}
	}
}

func TestDecodeDoHGETRejectsCRAndLF(t *testing.T) {
	encoded := base64.RawURLEncoding.EncodeToString(testDNSQuery(0x97))
	for _, escape := range []string{"%0A", "%0D", "%0D%0A"} {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns="+encoded[:4]+escape+encoded[4:], nil)
		if _, err := decodeDoHQuery(httptest.NewRecorder(), req); err != errInvalidDNSParameter {
			t.Fatalf("dns value with %s: error=%v; want %v", escape, err, errInvalidDNSParameter)
		}
	}
	// A clean value still decodes.
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/dns-query?dns="+encoded, nil)
	if got, err := decodeDoHQuery(httptest.NewRecorder(), req); err != nil || !bytes.Equal(got, testDNSQuery(0x97)) {
		t.Fatalf("clean GET value: got=%v err=%v", got, err)
	}
}

func TestConfiguredTrustedProxiesUsesDefaultsOnlyWhenUnset(t *testing.T) {
	defaults := configuredTrustedProxies(true, "", false)
	if len(defaults) == 0 {
		t.Fatal("unset TRUSTED_PROXIES should use the documented platform defaults")
	}
	if !(&server{trustedProxies: defaults}).peerTrusted(net.ParseIP("10.1.2.3")) {
		t.Fatal("default trusted networks should include RFC 1918 private ranges")
	}
	if (&server{trustedProxies: defaults}).peerTrusted(net.ParseIP("127.0.0.1")) {
		t.Fatal("loopback should be trusted separately, not duplicated in the default CIDR list")
	}

	explicit := configuredTrustedProxies(true, "192.0.2.10,not-a-network", true)
	if len(explicit) != 1 || !(&server{trustedProxies: explicit}).peerTrusted(net.ParseIP("192.0.2.10")) {
		t.Fatalf("explicit trusted network list was not applied: %v", explicit)
	}
	if (&server{trustedProxies: explicit}).peerTrusted(net.ParseIP("10.1.2.3")) {
		t.Fatal("explicit trusted network list unexpectedly inherited private-network defaults")
	}

	for _, value := range []string{"", "not-a-network"} {
		got := configuredTrustedProxies(true, value, true)
		if len(got) != 0 {
			t.Fatalf("explicit TRUSTED_PROXIES=%q should fail closed, got %v", value, got)
		}
	}
	if got := configuredTrustedProxies(false, "192.0.2.10", true); len(got) != 0 {
		t.Fatalf("TRUST_PROXY=false should disable trusted networks, got %v", got)
	}
}

func TestClientIdentityTrustsHeadersOnlyFromConfiguredPeers(t *testing.T) {
	s := &server{
		trustProxy:     true,
		trustedProxies: parseCIDRList("192.0.2.0/24"),
		requireIdent:   true,
	}

	trustedReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	trustedReq.RemoteAddr = "192.0.2.10:443"
	trustedReq.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got, err := s.clientIdentity(trustedReq); err != nil || got != "198.51.100.7" {
		t.Fatalf("trusted peer identity=(%q, %v); want (198.51.100.7, nil)", got, err)
	}

	untrustedReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	untrustedReq.RemoteAddr = "203.0.113.10:443"
	untrustedReq.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got, err := s.clientIdentity(untrustedReq); err != nil || got != "203.0.113.10" {
		t.Fatalf("untrusted peer identity=(%q, %v); want TCP peer 203.0.113.10", got, err)
	}
}

func TestClientIdentityNormalizesScopedIPv6ProxyPeers(t *testing.T) {
	s := &server{
		trustProxy:     true,
		trustedProxies: parseCIDRList("fe80::/10"),
		requireIdent:   true,
	}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "[fe80::1%eth0]:443"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got, err := s.clientIdentity(req); err != nil || got != "198.51.100.7" {
		t.Fatalf("scoped IPv6 trusted peer identity=(%q, %v); want (198.51.100.7, nil)", got, err)
	}
}

func TestClientIdentityTrustsLoopbackEvenWhenTrustedProxyListIsEmpty(t *testing.T) {
	s := &server{
		trustProxy:     true,
		trustedProxies: configuredTrustedProxies(true, "", true),
		requireIdent:   true,
	}
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	req.RemoteAddr = "127.0.0.1:443"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got, err := s.clientIdentity(req); err != nil || got != "198.51.100.7" {
		t.Fatalf("loopback peer identity=(%q, %v); want (198.51.100.7, nil)", got, err)
	}
}

func TestClientIdentityRequiresIdentityFromNonLoopbackTrustedPeer(t *testing.T) {
	s := &server{
		trustProxy:     true,
		trustedProxies: parseCIDRList("192.0.2.0/24"),
		requireIdent:   true,
	}
	trustedReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	trustedReq.RemoteAddr = "192.0.2.10:443"
	if got, err := s.clientIdentity(trustedReq); got != "" || !errors.Is(err, errNoClientIdentity) {
		t.Fatalf("missing trusted identity=(%q, %v); want errNoClientIdentity", got, err)
	}

	loopbackReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	loopbackReq.RemoteAddr = "[::1]"
	if got, err := s.clientIdentity(loopbackReq); err != nil || got != "::1" {
		t.Fatalf("bare loopback identity=(%q, %v); want (::1, nil)", got, err)
	}
}

func TestClientIdentityRequiresValidSignatureWhenSecretIsConfigured(t *testing.T) {
	const secret = "test-shared-secret"
	const identity = "198.51.100.7"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(identity))
	signature := hex.EncodeToString(mac.Sum(nil))

	s := &server{
		trustProxy:     true,
		trustedProxies: parseCIDRList("192.0.2.0/24"),
		trustSecret:    secret,
		trustHeader:    defaultTrustHeader,
		requireIdent:   true,
	}
	validReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	validReq.RemoteAddr = "192.0.2.10:443"
	validReq.Header.Set(defaultTrustHeader, identity)
	validReq.Header.Set(defaultTrustHeader+"-Sig", signature)
	if got, err := s.clientIdentity(validReq); err != nil || got != identity {
		t.Fatalf("valid signed identity=(%q, %v); want (%s, nil)", got, err, identity)
	}

	// The shared secret is opaque key material too: leading and trailing
	// whitespace must be preserved rather than silently trimmed at startup.
	const spacedSecret = " test-shared-secret "
	spacedSecretMAC := hmac.New(sha256.New, []byte(spacedSecret))
	_, _ = spacedSecretMAC.Write([]byte(identity))
	spacedSecretReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	spacedSecretReq.RemoteAddr = "192.0.2.10:443"
	spacedSecretReq.Header.Set(defaultTrustHeader, identity)
	spacedSecretReq.Header.Set(defaultTrustHeader+"-Sig", hex.EncodeToString(spacedSecretMAC.Sum(nil)))
	s.trustSecret = spacedSecret
	if got, err := s.clientIdentity(spacedSecretReq); err != nil || got != identity {
		t.Fatalf("whitespace-preserving signed identity=(%q, %v); want (%s, nil)", got, err, identity)
	}
	s.trustSecret = secret

	// The signature covers the exact header value, including surrounding
	// whitespace; only after verification is the IP value normalized.
	const spacedIdentity = " 198.51.100.7 "
	spacedMAC := hmac.New(sha256.New, []byte(secret))
	_, _ = spacedMAC.Write([]byte(spacedIdentity))
	spacedReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	spacedReq.RemoteAddr = "192.0.2.10:443"
	spacedReq.Header.Set(defaultTrustHeader, spacedIdentity)
	spacedReq.Header.Set(defaultTrustHeader+"-Sig", hex.EncodeToString(spacedMAC.Sum(nil)))
	if got, err := s.clientIdentity(spacedReq); err != nil || got != identity {
		t.Fatalf("exact-value signed identity=(%q, %v); want (%s, nil)", got, err, identity)
	}

	invalidReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	invalidReq.RemoteAddr = "192.0.2.10:443"
	invalidReq.Header.Set(defaultTrustHeader, identity)
	invalidReq.Header.Set(defaultTrustHeader+"-Sig", "invalid")
	invalidReq.Header.Set("CF-Connecting-IP", identity)
	if got, err := s.clientIdentity(invalidReq); got != "" || !errors.Is(err, errNoClientIdentity) {
		t.Fatalf("invalid signed identity=(%q, %v); want errNoClientIdentity", got, err)
	}

	uppercaseReq := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	uppercaseReq.RemoteAddr = "192.0.2.10:443"
	uppercaseReq.Header.Set(defaultTrustHeader, identity)
	uppercaseReq.Header.Set(defaultTrustHeader+"-Sig", strings.ToUpper(signature))
	if got, err := s.clientIdentity(uppercaseReq); got != "" || !errors.Is(err, errNoClientIdentity) {
		t.Fatalf("uppercase signed identity=(%q, %v); want errNoClientIdentity", got, err)
	}
}

func TestHealthLimiterGroupsIPv6ClientsByConfiguredPrefix(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s := &server{
		backendAddr:   ln.Addr().String(),
		healthLimiter: newLimiter(1, time.Minute, 4),
		v6Prefix:      64,
	}
	request := func(remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		s.health(rec, req)
		return rec
	}

	if rec := request("[2001:db8:1234:5678::1]:1000"); rec.Code != http.StatusOK {
		t.Fatalf("first health request status=%d; want 200", rec.Code)
	}
	if rec := request("[2001:db8:1234:5678::2]:1001"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("rotated IPv6 address in the same /64 status=%d; want 429", rec.Code)
	}
}

func TestHealthLimiterDistinguishesRateLimitFromCapacity(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s := &server{
		backendAddr:   ln.Addr().String(),
		healthLimiter: newLimiter(1, time.Minute, 1),
	}
	request := func(remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		s.health(rec, req)
		return rec
	}

	if rec := request("198.51.100.1:1000"); rec.Code != http.StatusOK {
		t.Fatalf("first health request status=%d; want 200", rec.Code)
	}
	if rec := request("198.51.100.1:1001"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-budget health request status=%d; want 429", rec.Code)
	} else if rec.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited health request is missing Retry-After")
	}
	if rec := request("198.51.100.2:1002"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new health client at capacity status=%d; want 503", rec.Code)
	} else if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("capacity rejection Retry-After=%q; want no per-client retry delay", got)
	}
}

func runEntrypointConfigGuard(t *testing.T, config string) error {
	t.Helper()
	return runEntrypointConfigGuardWithPort(t, config, "")
}

func runEntrypointConfigGuardWithPort(t *testing.T, config, port string) error {
	t.Helper()

	script, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		return fmt.Errorf("read entrypoint.sh: %w", err)
	}
	const supervisionMarker = "# Create supervision state only after configuration guards pass"
	prefix, _, found := strings.Cut(string(script), supervisionMarker)
	if !found {
		return fmt.Errorf("entrypoint.sh is missing the configuration-guard boundary marker")
	}

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		return fmt.Errorf("write test config: %w", err)
	}
	prefix = strings.ReplaceAll(prefix, "/etc/blocky/config.yml", configPath)
	scriptPath := filepath.Join(tempDir, "guard.sh")
	if err := os.WriteFile(scriptPath, []byte(prefix), 0o700); err != nil {
		return fmt.Errorf("write test guard: %w", err)
	}

	cmd := exec.Command("sh", scriptPath)
	cmd.Env = make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "PORT=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "PORT="+port)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("entrypoint config guard failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func TestEntrypointConfigGuard(t *testing.T) {
	valid := "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n"
	projectConfig, err := os.ReadFile("config.yml")
	if err != nil {
		t.Fatalf("read project config.yml: %v", err)
	}
	cases := []struct {
		name       string
		config     string
		wantReject bool
	}{
		{name: "valid block mapping", config: valid},
		{name: "actual project config", config: string(projectConfig)},
		{
			name:   "quoted listener keys and values",
			config: "'ports':\n  'dns': '127.0.0.1:5353'\n  'http': \"127.0.0.1:8053\" # expected backend\n",
		},
		{
			name:   "valid explicit DoH path",
			config: "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  dohPath: /dns-query\n",
		},
		{
			name:   "valid freeBind false boolean",
			config: "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: false\n",
		},
		{
			name:   "valid freeBind true boolean",
			config: "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: true\n",
		},
		{
			name:       "quoted freeBind true is a string, not a YAML boolean",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: \"true\"\n",
			wantReject: true,
		},
		{
			name:       "single-quoted freeBind false is a string, not a YAML boolean",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  'freeBind': 'false'\n",
			wantReject: true,
		},
		{
			name:   "UTF-8 byte-order mark before valid ports mapping",
			config: "\xef\xbb\xbfports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
		},
		{
			name:   "CRLF line endings on valid ports mapping",
			config: "ports:\r\n  dns: 127.0.0.1:5353\r\n  http: 127.0.0.1:8053\r\n",
		},
		{
			name:       "tab-indented listeners are rejected (YAML forbids tab indentation)",
			config:     "ports:\n\tdns: 127.0.0.1:5353\n\thttp: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "CRLF line endings still reject TLS listener",
			config:     "ports:\r\n  dns: 127.0.0.1:5353\r\n  http: 127.0.0.1:8053\r\n  tls: 8530\r\n",
			wantReject: true,
		},
		{
			name:       "byte-order mark does not hide a privileged DNS listener",
			config:     "\xef\xbb\xbfports:\n  dns: 127.0.0.1:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "DNS listener must remain one fixed scalar",
			config:     "ports:\n  dns: [127.0.0.1:5353]\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "multi-line flow list hides privileged listener",
			config:     "ports:\n  dns: [\n    127.0.0.1:5353,\n    [::]:53\n  ]\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "block list hides privileged listener",
			config:     "ports:\n  dns:\n    - 127.0.0.1:5353\n    - [::]:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "block list cannot extend a fixed DNS scalar",
			config:     "ports:\n  dns: 127.0.0.1:5353\n    - 127.0.0.1:5354\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "block list cannot extend the fixed HTTP scalar",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n    - 127.0.0.1:8054\n",
			wantReject: true,
		},
		{
			name:       "plain scalar continuation after DNS listener is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n    127.0.0.1:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "incomplete flow list",
			config:     "ports:\n  dns: [127.0.0.1:5353,\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "inline ports mapping",
			config:     "ports: {dns: 127.0.0.1:5353, http: 127.0.0.1:8053}\n",
			wantReject: true,
		},
		{
			name:       "duplicate ports mappings",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\nports:\n  dns: 127.0.0.1:5354\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "duplicate direct http keys",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "missing http backend",
			config:     "ports:\n  dns: 127.0.0.1:5353\n",
			wantReject: true,
		},
		{
			name:       "list-valued http backend",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: [127.0.0.1:8053]\n",
			wantReject: true,
		},
		{
			name:       "missing dns listener cannot restore default",
			config:     "ports:\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "null dns listener cannot restore default",
			config:     "ports:\n  dns: null\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "nested dns is not the listener setting",
			config:     "ports:\n  custom:\n    dns: 127.0.0.1:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "nested listener cannot follow a scalar listener",
			config:     "ports:\n  dns: 127.0.0.1:5353\n    tls: 853\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "privileged scalar listener",
			config:     strings.Replace(valid, "127.0.0.1:5353", "127.0.0.1:53", 1),
			wantReject: true,
		},
		{
			name:       "privileged listener hidden by quoted key",
			config:     "ports:\n  \"dns\": 127.0.0.1:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "YAML alias listener",
			config:     "defaults: &listener 127.0.0.1:53\nports:\n  dns: *listener\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "YAML merge key",
			config:     "defaults: &ports\n  dns: 127.0.0.1:53\nports:\n  <<: *ports\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "block scalar listener",
			config:     "ports:\n  dns: |\n    127.0.0.1:53\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "multi-line quoted listener",
			config:     "ports:\n  dns: \"127.0.0.1:\n    53\"\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "empty dns would restore Blocky default",
			config:     "ports:\n  dns: []\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "mismatched backend address",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8054\n",
			wantReject: true,
		},
		{
			name:       "embedded whitespace is not normalized away",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: \"127.0.0.1: 8053\"\n",
			wantReject: true,
		},
		{
			name:       "comment inside quoted backend is not stripped",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: \"127.0.0.1:8053 # not a comment\"\n",
			wantReject: true,
		},
		{
			name:       "nested http is not the backend setting",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  custom:\n    http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "DNS wildcard port is not loopback-only",
			config:     "ports:\n  dns: 5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "DNS wildcard address is not loopback-only",
			config:     "ports:\n  dns: :5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "extra unprivileged TLS listener is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  tls: 8530\n",
			wantReject: true,
		},
		{
			name:       "extra unprivileged HTTPS listener is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  https: 8443\n",
			wantReject: true,
		},
		{
			name:       "disabled TLS listener placeholder is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  tls: 0\n",
			wantReject: true,
		},
		{
			name:       "empty HTTPS listener placeholder is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  https:\n",
			wantReject: true,
		},
		{
			name:       "custom DoH path conflicts with gateway backend route",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  dohPath: /custom-query\n",
			wantReject: true,
		},
		{
			name:       "PROXY protocol conflicts with gateway backend",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  proxyProtocol: [http]\n",
			wantReject: true,
		},
		{
			name:       "unknown ports setting fails closed",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  futureListener: 9000\n",
			wantReject: true,
		},
		{
			name:       "freeBind must be a boolean scalar",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: {enabled: false}\n",
			wantReject: true,
		},
		{
			name:       "freeBind list is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: [false]\n",
			wantReject: true,
		},
		{
			name:       "freeBind null is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: null\n",
			wantReject: true,
		},
		{
			name:       "freeBind alias is rejected",
			config:     "defaults: &enabled true\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: *enabled\n",
			wantReject: true,
		},
		{
			name:       "freeBind nested mapping is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind:\n    enabled: false\n",
			wantReject: true,
		},
		{
			name:       "duplicate freeBind keys are rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  freeBind: false\n  freeBind: true\n",
			wantReject: true,
		},
		{
			name:       "explicit YAML mapping key cannot hide TLS listener",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  ? tls\n  : 8530\n",
			wantReject: true,
		},
		{
			name:       "tagged YAML key cannot hide TLS listener",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  !!str tls: 8530\n",
			wantReject: true,
		},
		{
			name:       "aliased YAML key cannot hide TLS listener",
			config:     "defaults: &listener tls\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n  *listener: 8530\n",
			wantReject: true,
		},
		{
			name:       "later document cannot hide merged TLS listener behind explicit ports key",
			config:     "---\n? ports\n: {tls: 853}\n---\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "multiple YAML documents are rejected even when the later mapping looks safe",
			config:     "---\nother: value\n---\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "escaped top-level key cannot shadow the checked ports mapping",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n\"por\\u0074s\": {tls: 853}\n",
			wantReject: true,
		},
		{
			name:       "top-level YAML merge key is rejected instead of resolved implicitly",
			config:     "defaults: &defaults\n  ports:\n    dns: 127.0.0.1:53\n    http: 127.0.0.1:8053\n<<: *defaults\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "explicit top-level key cannot shadow the checked ports mapping",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n? ports\n: {tls: 853}\n",
			wantReject: true,
		},
		{
			name:       "tagged top-level key cannot shadow the checked ports mapping",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n!!str ports: {tls: 853}\n",
			wantReject: true,
		},
		{
			name:       "anchored top-level key cannot shadow the checked ports mapping",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n&portsKey ports: {tls: 853}\n",
			wantReject: true,
		},
		{
			name:       "aliased top-level key cannot shadow the checked ports mapping",
			config:     "key: &portsKey ports\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n? *portsKey\n: {tls: 853}\n",
			wantReject: true,
		},
		{
			name:       "YAML document end marker is rejected",
			config:     "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n...\n",
			wantReject: true,
		},
		{
			name:       "YAML version directives are rejected",
			config:     "%YAML 1.2\n---\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
		{
			name:       "YAML tag directives are rejected",
			config:     "%TAG ! tag:example.com,2026:\n---\nports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n",
			wantReject: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := runEntrypointConfigGuard(t, tc.config)
			if tc.wantReject && err == nil {
				t.Fatal("configuration was accepted; want fail-closed rejection")
			}
			if !tc.wantReject && err != nil {
				t.Fatalf("valid configuration rejected: %v", err)
			}
		})
	}
}

func TestEntrypointPublicPortGuard(t *testing.T) {
	valid := "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n"
	cases := []struct {
		name       string
		port       string
		wantReject bool
	}{
		{name: "unset default", port: ""},
		{name: "whitespace default", port: "   "},
		{name: "normal port", port: "8080"},
		{name: "leading colon", port: ":8080"},
		{name: "leading and trailing whitespace", port: " 8080 "},
		{name: "non-breaking spaces are not trimmed", port: "\u00a08080\u00a0", wantReject: true},
		{name: "leading zeroes", port: "01024"},
		{name: "long leading-zero prefix", port: "000000000000000000000000000000001024"},
		{name: "maximum TCP port", port: "65535"},
		{name: "port zero would select ephemeral listener", port: "0", wantReject: true},
		{name: "zero with leading zeroes", port: "000", wantReject: true},
		{name: "bare colon would select ephemeral listener", port: ":", wantReject: true},
		{name: "colon zero would select ephemeral listener", port: ":0", wantReject: true},
		{name: "privileged port", port: "1023", wantReject: true},
		{name: "colon privileged port", port: ":1023", wantReject: true},
		{name: "above maximum TCP port", port: "65536", wantReject: true},
		{name: "non-numeric port", port: "abc", wantReject: true},
		{name: "multiple colon components", port: "8080:1", wantReject: true},
		{name: "embedded whitespace", port: "8 080", wantReject: true},
		{name: "negative port", port: "-1", wantReject: true},
		{name: "signed port", port: "+8080", wantReject: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := runEntrypointConfigGuardWithPort(t, valid, tc.port)
			if tc.wantReject && err == nil {
				t.Fatalf("PORT=%q was accepted; want fail-closed rejection", tc.port)
			}
			if !tc.wantReject && err != nil {
				t.Fatalf("PORT=%q was rejected: %v", tc.port, err)
			}
		})
	}
}

func TestEntrypointSupervisorKeepsFirstChildExitStatus(t *testing.T) {
	script, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatalf("read entrypoint.sh: %v", err)
	}
	const startMarker = "run_supervised() {"
	const endMarker = "\n}\n\n# Send TERM to one supervised process"
	start := strings.Index(string(script), startMarker)
	if start < 0 {
		t.Fatal("entrypoint.sh is missing run_supervised")
	}
	endRelative := strings.Index(string(script[start:]), endMarker)
	if endRelative < 0 {
		t.Fatal("entrypoint.sh run_supervised boundary changed")
	}
	supervisor := string(script[start : start+endRelative+2])

	// Both children finish before the parent could observe its next one-second
	// poll. The faster child must win regardless of which service was launched
	// first; this catches the old fixed Blocky-before-gateway status check.
	cases := []struct {
		name          string
		firstCommand  string
		secondCommand string
		wantStatus    string
	}{
		{
			name:          "gateway exits first",
			firstCommand:  "sleep 0.20; exit 23",
			secondCommand: "sleep 0.02; exit 17",
			wantStatus:    "17",
		},
		{
			name:          "blocky exits first",
			firstCommand:  "sleep 0.02; exit 23",
			secondCommand: "sleep 0.20; exit 17",
			wantStatus:    "23",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statusPath := filepath.Join(t.TempDir(), "first-exit")
			shellQuote := func(value string) string {
				return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
			}
			scriptBody := "#!/bin/sh\nset -eu\nFIRST_EXIT_STATUS=" + shellQuote(statusPath) + "\n" + supervisor + "\n" +
				"run_supervised sh -c " + shellQuote(tc.firstCommand) + " &\nfirst_pid=$!\n" +
				"run_supervised sh -c " + shellQuote(tc.secondCommand) + " &\nsecond_pid=$!\n" +
				"sleep 0.35\n" +
				"got=$(cat \"$FIRST_EXIT_STATUS\")\n" +
				"if [ \"$got\" != " + shellQuote(tc.wantStatus) + " ]; then printf 'first status=%s, want %s\\n' \"$got\" " + shellQuote(tc.wantStatus) + " >&2; exit 1; fi\n" +
				"wait \"$first_pid\" 2>/dev/null || :\nwait \"$second_pid\" 2>/dev/null || :\n"
			scriptPath := filepath.Join(t.TempDir(), "supervisor-test.sh")
			if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
				t.Fatalf("write supervisor test: %v", err)
			}
			output, err := exec.Command("sh", scriptPath).CombinedOutput()
			if err != nil {
				t.Fatalf("supervisor regression failed: %v: %s", err, strings.TrimSpace(string(output)))
			}
		})
	}
}

func TestLimiterKeyIPv4FastPathKeepsIdentityText(t *testing.T) {
	// IPv4 and unparseable identities skip the netip round trip; their key must
	// still be the identity text exactly as clientIdentity produced it.
	for _, ip := range []string{"198.51.100.7", "01.2.3.4", "not-an-ip", ""} {
		if got := limiterKey(ip, 64); got != ip {
			t.Fatalf("limiterKey(%q)=%q; want unchanged", ip, got)
		}
	}
	if got := limiterKey("2001:db8:1234:5678::9", 64); got != "2001:db8:1234:5678::/64" {
		t.Fatalf("IPv6 limiterKey=%q; want the /64 prefix key", got)
	}
}

func TestDoHRejectsShortUpstreamBodyWithLongContentLength(t *testing.T) {
	query := testDNSQuery(0xA1)
	response := testDNSResponse(query)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		w.Header().Set("Content-Length", strconv.Itoa(len(response)+1))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(response)
	})
	defer cleanup()

	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502 for a short upstream body with a longer declared Content-Length", rec.Code)
	}
}

type truncatedUnknownLengthBody struct {
	data []byte
	done bool
}

func (b *truncatedUnknownLengthBody) Read(p []byte) (int, error) {
	if !b.done {
		b.done = true
		return copy(p, b.data), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (b *truncatedUnknownLengthBody) Close() error { return nil }

func TestDoHRejectsTruncatedUnknownLengthUpstreamBody(t *testing.T) {
	query := testDNSQuery(0xA2)
	response := testDNSResponse(query)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the custom transport must handle this request")
	})
	defer cleanup()
	s.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
			Body:          &truncatedUnknownLengthBody{data: response},
			ContentLength: -1,
			Request:       r,
		}, nil
	})}

	rec := postDoH(s, query, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502 for a truncated unknown-length upstream body", rec.Code)
	}
}

func TestDoHRejectsTruncatedChunkedUpstreamHTTPResponse(t *testing.T) {
	query := testDNSQuery(0xA4)
	response := testDNSResponse(query)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	upstreamDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			upstreamDone <- fmt.Errorf("accept upstream connection: %w", err)
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			upstreamDone <- fmt.Errorf("set upstream deadline: %w", err)
			return
		}

		reader := bufio.NewReader(conn)
		var contentLength int64 = -1
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				upstreamDone <- fmt.Errorf("read gateway request headers: %w", err)
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			name, value, found := strings.Cut(line, ":")
			if found && strings.EqualFold(name, "Content-Length") {
				contentLength, err = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if err != nil {
					upstreamDone <- fmt.Errorf("parse gateway request Content-Length: %w", err)
					return
				}
			}
		}
		if contentLength < 0 {
			upstreamDone <- errors.New("gateway request did not include Content-Length")
			return
		}
		if _, err := io.CopyN(io.Discard, reader, contentLength); err != nil {
			upstreamDone <- fmt.Errorf("read gateway request body: %w", err)
			return
		}

		// Send one complete DNS-sized chunk but deliberately omit the terminal
		// zero-length chunk. net/http must report the truncated transfer rather
		// than treating the valid-looking DNS payload as a clean unknown-length EOF.
		if _, err := fmt.Fprintf(conn,
			"HTTP/1.1 200 OK\r\nContent-Type: application/dns-message\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n%x\r\n",
			len(response)); err != nil {
			upstreamDone <- fmt.Errorf("write truncated chunked headers: %w", err)
			return
		}
		if _, err := conn.Write(response); err != nil {
			upstreamDone <- fmt.Errorf("write chunked DNS response: %w", err)
			return
		}
		if _, err := conn.Write([]byte("\r\n")); err != nil {
			upstreamDone <- fmt.Errorf("finish truncated chunk: %w", err)
			return
		}
		upstreamDone <- nil
	}()

	s := &server{
		client:      &http.Client{Transport: &http.Transport{}},
		backendURL:  "http://" + listener.Addr().String() + "/dns-query",
		backendAddr: "127.0.0.1:1",
		limiter:     newLimiter(defaultRate, defaultWindow, 10),
		concurrent:  make(chan struct{}, defaultMaxConcurrent),
	}
	rec := postDoH(s, query, "")
	if err := <-upstreamDone; err != nil {
		t.Fatalf("truncated HTTP fixture failed: %v", err)
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d; want 502 for a chunked HTTP response missing its terminal chunk", rec.Code)
	}
}

func TestDoHAcceptsCleanEOFForUnknownLengthUpstreamBody(t *testing.T) {
	query := testDNSQuery(0xA3)
	response := testDNSResponse(query)
	s, cleanup := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("the custom transport must handle this request")
	})
	defer cleanup()
	s.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
			Body:          io.NopCloser(bytes.NewReader(response)),
			ContentLength: -1,
			Request:       r,
		}, nil
	})}

	rec := postDoH(s, query, "")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), response) {
		t.Fatalf("status=%d body=%x; want a valid 200 DNS response for a clean unknown-length EOF", rec.Code, rec.Body.Bytes())
	}
}

// processRunning reports whether pid is alive. A zombie or a reaped PID counts
// as stopped, because the process has already exited.
func processRunning(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The format is "pid (comm) state ...", and comm may contain spaces or
	// parentheses, so the state is the field after the last ')'.
	i := bytes.LastIndexByte(data, ')')
	if i < 0 || i+2 >= len(data) {
		return true
	}
	state := data[i+2]
	return state != 'Z' && state != 'X'
}

// writeStandInProgram writes a shell program that records its PID and then
// replaces itself with sleep, so the recorded PID is the running process.
func writeStandInProgram(t *testing.T, dir, name, pidFile string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	body := "#!/bin/sh\necho $$ > " + pidFile + "\nexec sleep 300\n"
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write stand-in %s: %v", name, err)
	}
	return path
}

// readStandInPID waits until a stand-in has recorded its PID.
func readStandInPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("stand-in did not record its PID in %s", pidFile)
	return 0
}

// TestEntrypointSignalsStopSupervisedChildren runs the real entrypoint with
// stand-in Blocky and gateway programs. Each catchable shutdown signal must
// stop both children and remove the supervision directory. Before HUP and QUIT
// were trapped, a HUP ended the shell without its EXIT cleanup, leaving both
// children running as orphans.
func TestEntrypointSignalsStopSupervisedChildren(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("process-state checks need Linux /proc")
	}
	for _, name := range []string{"sh", "sleep"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is not available: %v", name, err)
		}
	}
	script, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatalf("read entrypoint.sh: %v", err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			tempDir := t.TempDir()
			configPath := filepath.Join(tempDir, "config.yml")
			config := "ports:\n  dns: 127.0.0.1:5353\n  http: 127.0.0.1:8053\n"
			if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			blockyPIDFile := filepath.Join(tempDir, "blocky.pid")
			gatewayPIDFile := filepath.Join(tempDir, "gateway.pid")
			blockyStub := writeStandInProgram(t, tempDir, "blocky-stub", blockyPIDFile)
			gatewayStub := writeStandInProgram(t, tempDir, "gateway-stub", gatewayPIDFile)

			body := string(script)
			for _, edit := range [][2]string{
				{"BLOCKY_CONFIG=/etc/blocky/config.yml", "BLOCKY_CONFIG=" + configPath},
				{"run_supervised /blocky --config", "run_supervised " + blockyStub + " --config"},
				{"run_supervised /doh-gateway &", "run_supervised " + gatewayStub + " &"},
			} {
				if strings.Count(body, edit[0]) != 1 {
					t.Fatalf("entrypoint.sh no longer contains %q exactly once", edit[0])
				}
				body = strings.Replace(body, edit[0], edit[1], 1)
			}
			entrypoint := filepath.Join(tempDir, "entrypoint.sh")
			if err := os.WriteFile(entrypoint, []byte(body), 0o700); err != nil {
				t.Fatalf("write entrypoint copy: %v", err)
			}

			env := make([]string, 0, len(os.Environ())+2)
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "PORT=") && !strings.HasPrefix(entry, "TMPDIR=") {
					env = append(env, entry)
				}
			}
			cmd := exec.Command("sh", entrypoint)
			cmd.Env = append(env, "PORT=8080", "TMPDIR="+tempDir)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start entrypoint: %v", err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			defer func() {
				_ = cmd.Process.Kill()
			}()

			blockyPID := readStandInPID(t, blockyPIDFile)
			gatewayPID := readStandInPID(t, gatewayPIDFile)
			for _, pid := range []int{blockyPID, gatewayPID} {
				p := pid
				t.Cleanup(func() { _ = syscall.Kill(p, syscall.SIGKILL) })
			}

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatalf("send %v to entrypoint: %v", sig, err)
			}
			select {
			case err := <-waited:
				if err != nil {
					t.Fatalf("entrypoint exited with error after %v: %v", sig, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("entrypoint did not exit within 10s after %v", sig)
			}

			for _, child := range []struct {
				name string
				pid  int
			}{{"blocky", blockyPID}, {"gateway", gatewayPID}} {
				deadline := time.Now().Add(3 * time.Second)
				for processRunning(child.pid) && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				if processRunning(child.pid) {
					t.Fatalf("%s child (pid %d) is still running after %v: orphaned", child.name, child.pid, sig)
				}
			}
			leftovers, _ := filepath.Glob(filepath.Join(tempDir, "doh-gateway-status.*"))
			if len(leftovers) != 0 {
				t.Fatalf("supervision directory leaked after %v: %v", sig, leftovers)
			}
		})
	}
}
