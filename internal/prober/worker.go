package prober

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultMaxJitter   = 1500 * time.Millisecond
	defaultConcurrency = 64
)

var (
	errSSRFBlocked = errors.New("SSRF Alert: Request to Cloud Metadata Server explicitly blocked")

	blockedMetadataIPs = []netip.Addr{
		netip.MustParseAddr("169.254.169.254"),
		netip.MustParseAddr("169.254.170.2"),
		netip.MustParseAddr("100.100.100.200"),
		netip.MustParseAddr("fd00:ec2::254"),
	}
)

// Option configures Execute.
type Option func(*runner)

// WithoutStagger disables the random pre-probe stagger delay.
func WithoutStagger() Option {
	return func(r *runner) {
		r.jitter = func() time.Duration { return 0 }
	}
}

type runner struct {
	maxConcurrency int
	jitter         func() time.Duration
	now            func() time.Time
	lookupIP       func(ctx context.Context, host string) ([]netip.Addr, error)
	rootCAs        *x509.CertPool
	roundTrip      func(*http.Request) (*http.Response, error)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Execute probes every enabled target in plan and returns the summary. It calls
// publish once per result as each probe finishes, always from the calling
// goroutine, so calls within one Execute never overlap. Skipped targets are not
// published.
func Execute(ctx context.Context, plan Plan, publish func(Result), opts ...Option) Summary {
	var r runner
	for _, opt := range opts {
		if opt != nil {
			opt(&r)
		}
	}
	return r.execute(ctx, plan, publish)
}

func (r runner) execute(ctx context.Context, plan Plan, publish func(Result)) Summary {
	if ctx == nil {
		ctx = context.Background()
	}
	now := r.now
	if now == nil {
		now = time.Now
	}
	jitter := r.jitter
	if jitter == nil {
		jitter = func() time.Duration {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(defaultMaxJitter)))
			if err != nil {
				return 0
			}
			return time.Duration(n.Int64())
		}
	}

	start := now()
	summary := Summary{
		Total:   plan.total,
		Skipped: len(plan.skipped),
	}

	if len(plan.skipped) > 0 {
		summary.SkippedResults = make([]Result, len(plan.skipped))
		for i, target := range plan.skipped {
			summary.SkippedResults[i] = Result{
				Name:       target.name,
				URL:        target.url,
				Method:     target.method,
				SkipReason: "target disabled",
				Timestamp:  now(),
				Tags:       target.tags,
			}
		}
	}

	if len(plan.enabled) == 0 {
		summary.Duration = now().Sub(start)
		return summary
	}

	clients, cleanup := r.buildClients(plan.enabled)
	defer cleanup()

	workers := r.maxConcurrency
	if workers <= 0 {
		workers = defaultConcurrency
	}
	if workers > len(plan.enabled) {
		workers = len(plan.enabled)
	}

	type jobResult struct {
		index  int
		result Result
	}

	n := len(plan.enabled)
	dependents := make([][]int, n)
	remaining := make([]int, n)
	outcomes := make([]targetOutcome, n)
	ready := make([]int, 0, n)
	for i, target := range plan.enabled {
		remaining[i] = len(target.dependsOn)
		if remaining[i] == 0 {
			ready = append(ready, i)
		}
		for _, dep := range target.dependsOn {
			dependents[dep] = append(dependents[dep], i)
		}
	}

	settle := func(startIdx int, startOutcome targetOutcome) {
		queue := []int{startIdx}
		outcomes[startIdx] = startOutcome
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			for _, depOf := range dependents[curr] {
				remaining[depOf]--
				if remaining[depOf] > 0 {
					continue
				}
				target := plan.enabled[depOf]
				if target.alwaysRun {
					ready = append(ready, depOf)
					continue
				}
				if reason, skip := skipReasonFor(plan.enabled, target.dependsOn, outcomes); skip {
					outcomes[depOf] = outcomeSkipped
					summary.Skipped++
					summary.SkippedResults = append(summary.SkippedResults, Result{
						Name:       target.name,
						URL:        target.url,
						Method:     target.method,
						SkipReason: reason,
						Timestamp:  now(),
						Tags:       target.tags,
					})
					queue = append(queue, depOf)
					continue
				}
				ready = append(ready, depOf)
			}
		}
	}

	dispatch := make(chan int)
	results := make(chan jobResult, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range dispatch {
				target := plan.enabled[idx]
				results <- jobResult{
					index:  idx,
					result: runTarget(ctx, target, clients[target.clientKey], now, jitter),
				}
			}
		}()
	}

	inFlight := 0
	for len(ready) > 0 || inFlight > 0 {
		var (
			sendCh chan<- int
			next   int
		)
		if len(ready) > 0 && inFlight < workers {
			sendCh = dispatch
			next = ready[0]
		}

		select {
		case sendCh <- next:
			ready = ready[1:]
			inFlight++
		case completed := <-results:
			inFlight--
			res := completed.result
			summary.Results = append(summary.Results, res)
			outcome := outcomeFailed
			if res.Up {
				summary.Passed++
				outcome = outcomePassed
			} else {
				summary.Failed++
			}
			if publish != nil {
				publish(res)
			}
			settle(completed.index, outcome)
		}
	}

	close(dispatch)
	wg.Wait()

	summary.Duration = now().Sub(start)
	return summary
}

type targetOutcome uint8

const (
	_ targetOutcome = iota
	outcomePassed
	outcomeFailed
	outcomeSkipped
)

func skipReasonFor(targets []preparedTarget, dependsOn []int, outcomes []targetOutcome) (string, bool) {
	for _, depIdx := range dependsOn {
		switch outcomes[depIdx] {
		case outcomeFailed:
			return fmt.Sprintf("dependency %q failed", targets[depIdx].name), true
		case outcomeSkipped:
			return fmt.Sprintf("dependency %q skipped", targets[depIdx].name), true
		}
	}
	return "", false
}

type clientKey struct {
	sslSkipVerify bool
	serverName    string
}

func (r runner) buildClients(targets []preparedTarget) (map[clientKey]*http.Client, func()) {
	clients := make(map[clientKey]*http.Client)
	var ownedTransports []*http.Transport
	cleanup := func() {
		for _, tr := range ownedTransports {
			tr.CloseIdleConnections()
		}
	}

	if r.roundTrip != nil {
		shared := &http.Client{
			CheckRedirect: noRedirect,
			Transport:     roundTripFunc(r.roundTrip),
		}
		for _, t := range targets {
			clients[t.clientKey] = shared
		}
		return clients, cleanup
	}

	dialContext := r.newSafeDialContext()
	for _, t := range targets {
		key := t.clientKey
		if _, exists := clients[key]; exists {
			continue
		}
		tr := newBaseTransport(dialContext, r.rootCAs, key)
		ownedTransports = append(ownedTransports, tr)
		clients[key] = &http.Client{
			CheckRedirect: noRedirect,
			Transport:     tr,
		}
	}
	return clients, cleanup
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func newBaseTransport(dialContext dialFunc, rootCAs *x509.CertPool, key clientKey) *http.Transport {
	tr := &http.Transport{
		DialContext:         dialContext,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
	}
	if rootCAs != nil || key.sslSkipVerify || key.serverName != "" {
		tr.TLSClientConfig = &tls.Config{
			RootCAs:            rootCAs,
			InsecureSkipVerify: key.sslSkipVerify, // #nosec G402 -- explicit per-target TLS opt-out
			ServerName:         key.serverName,
		}
	}
	return tr
}

func (r runner) newSafeDialContext() dialFunc {
	dialer := newSafeDialer()
	lookup := r.lookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}

		if ip, err := netip.ParseAddr(host); err == nil { // if NO error
			if isBlockedMetadataIP(ip) {
				return nil, errSSRFBlocked
			}
			return dialer.DialContext(ctx, network, addr)
		}

		addrs, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}

		for _, ip := range addrs {
			if isBlockedMetadataIP(ip) {
				return nil, errSSRFBlocked
			}
		}

		return dialCandidates(ctx, dialer, network, port, addrs)
	}
}

func dialCandidates(ctx context.Context, dialer *net.Dialer, network, port string, addrs []netip.Addr) (net.Conn, error) {
	if len(addrs) == 1 {
		return dialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].String(), port))
	}

	deadline, hasDeadline := ctx.Deadline()
	if dialer.Timeout > 0 {
		dialDeadline := time.Now().Add(dialer.Timeout)
		if !hasDeadline || dialDeadline.Before(deadline) {
			deadline = dialDeadline
			hasDeadline = true
		}
	}

	var firstErr error
	for i, ip := range addrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		attemptCtx := ctx
		var cancel context.CancelFunc
		remaining := len(addrs) - i
		if hasDeadline {
			budget := time.Until(deadline)
			if budget <= 0 {
				return nil, context.DeadlineExceeded
			}
			if remaining > 1 {
				attemptCtx, cancel = context.WithTimeout(ctx, budget/time.Duration(remaining))
			} else {
				attemptCtx, cancel = context.WithDeadline(ctx, deadline)
			}
		}

		conn, err := dialer.DialContext(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		if cancel != nil {
			cancel()
		}
		if err == nil { // if NO error
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	return nil, firstErr
}

func newSafeDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   blockMetadataDial,
	}
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func runTarget(ctx context.Context, t preparedTarget, client *http.Client, now func() time.Time, jitter func() time.Duration) Result {
	var err error
	if len(t.dependsOn) == 0 {
		err = sleepContext(ctx, jitter())
	} else {
		err = ctx.Err()
	}
	if err != nil {
		return Result{
			Name:      t.name,
			URL:       t.url,
			Method:    t.method,
			Timestamp: now(),
			Tags:      t.tags,
			Error:     err.Error(),
		}
	}

	return probeTarget(ctx, t, client, now)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func probeTarget(ctx context.Context, t preparedTarget, client *http.Client, now func() time.Time) Result {
	var lastResult Result
	for range t.attempts {
		var err error
		lastResult, err = probeTargetOnce(ctx, t, client, now)
		if lastResult.Up {
			return lastResult
		}
		if ctx.Err() != nil {
			return lastResult
		}
		if errors.Is(err, errSSRFBlocked) {
			return lastResult
		}
	}

	return lastResult
}

func probeTargetOnce(ctx context.Context, t preparedTarget, client *http.Client, now func() time.Time) (Result, error) {
	res := Result{
		Name:      t.name,
		URL:       t.url,
		Method:    t.method,
		Timestamp: now(),
		Tags:      t.tags,
	}

	if isBlockedMetadataHost(t.parsedURL) {
		res.Error = errSSRFBlocked.Error()
		return res, errSSRFBlocked
	}

	reqCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, t.method, t.url, bytes.NewBufferString(t.body))
	if err != nil {
		res.Error = err.Error()
		return res, err
	}
	req.Header = t.headers.Clone()
	if t.host != "" {
		req.Host = t.host
	}

	start := now()
	resp, err := client.Do(req)
	res.LatencyMS = now().Sub(start).Milliseconds()

	if err != nil {
		if errors.Is(err, errSSRFBlocked) {
			res.Error = errSSRFBlocked.Error()
			return res, errSSRFBlocked
		}
		res.Error = err.Error()
		return res, err
	}
	defer func() { _ = resp.Body.Close() }() // ignore close error on read body

	res.Status = resp.StatusCode

	// Read and truncate body to avoid logging enormous stack traces.
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		res.Error = err.Error()
		return res, err
	}

	respHeaders := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		if len(v) > 0 {
			respHeaders[k] = v[0]
		}
	}

	res.Body = string(bodyBytes)
	res.Headers = respHeaders

	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		cert := resp.TLS.PeerCertificates[0]
		res.SSLDaysLeft = int(cert.NotAfter.Sub(now()).Hours() / 24)
		res.SSLIssuer = cert.Issuer.String()
		res.SSLSubject = cert.Subject.String()
		res.SSLDNSNames = strings.Join(cert.DNSNames, ",")
	}

	res.Up, res.FailedAssertion = t.assertions.evaluate(res)

	return res, nil
}

func isBlockedMetadataHost(parsedURL *url.URL) bool {
	if parsedURL == nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsedURL.Hostname()), ".")
	if host == "metadata.google.internal" || host == "metadata.goog" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil { // if NO error
		return isBlockedMetadataIP(addr)
	}
	return false
}

func blockMetadataDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil
	}
	if isBlockedMetadataIP(ap.Addr()) {
		return errSSRFBlocked
	}
	return nil
}

func isBlockedMetadataIP(addr netip.Addr) bool {
	return slices.Contains(blockedMetadataIPs, addr.Unmap().WithZone(""))
}
