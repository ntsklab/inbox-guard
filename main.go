package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func isBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// acquireSlot takes one concurrency slot, waiting briefly for a burst to
// drain. It returns false when the server is saturated.
func acquireSlot(slots chan struct{}, wait time.Duration) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
}

func releaseSlot(slots chan struct{}) {
	<-slots
}

// proxyOutcome carries the result of proxying back to the request handler so
// the status page records each request exactly once with its final state.
type proxyOutcome struct {
	failed   bool
	canceled bool
}

const proxyOutcomeKey contextKey = "proxyOutcome"

func main() {
	cfg, err := loadConfig()
	if err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("invalid configuration", "err", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.logLevel}))

	statusStore := newStatusStore(Version)
	statusStore.aggregateDNS = cfg.statusAggDNS
	statusStore.metricsPort = cfg.metricsPort

	chain := buildFilterChain(cfg)

	if cfg.backend == "" {
		logger.Error("BACKEND environment variable is required but not set")
		os.Exit(1)
	}
	if cfg.mentionTarget != targetAlways && cfg.localDomain == "" {
		logger.Warn("MENTION_FILTER_TARGET is set but LOCAL_DOMAIN is empty; falling back to 'always' behavior")
	}
	backendURL, err := url.Parse(cfg.backend)
	if err != nil || !backendURL.IsAbs() || backendURL.Host == "" {
		logger.Error("invalid backend URL: must be an absolute URL with a host", "url", cfg.backend, "err", err)
		os.Exit(1)
	}
	// Only plain http backends on the trusted internal network are supported.
	// TLS to the backend is terminated by the outer reverse proxy, so https
	// here would hide the backend behind an opaque tunnel.
	if backendURL.Scheme != "http" {
		logger.Error("invalid backend URL scheme: only http is supported, https is not allowed", "url", cfg.backend)
		os.Exit(1)
	}
	proxy := httputil.NewSingleHostReverseProxy(backendURL)
	defaultDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalHost := req.Host
		defaultDirector(req)
		req.Host = originalHost
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		canceled := errors.Is(err, context.Canceled)
		if out, ok := r.Context().Value(proxyOutcomeKey).(*proxyOutcome); ok {
			out.failed = true
			out.canceled = canceled
		}
		untrackProxied()
		if canceled {
			trackCanceled()
			logger.Debug("proxy canceled", "err", err, "path", r.URL.Path)
			// The client is gone; there is nobody to write a response to.
			return
		}
		trackError()
		logger.Warn("proxy error", "err", err, "path", r.URL.Path)
		w.WriteHeader(http.StatusBadGateway)
	}

	mux := http.NewServeMux()
	slots := make(chan struct{}, cfg.maxConcurrent)
	recordError := func(r *http.Request, reason string) {
		statusStore.record(recvEvent{
			Time:   time.Now(),
			Status: eventError,
			Path:   r.URL.Path,
			Reason: reason,
		})
	}

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		trackRequest()

		// Never forward a client-supplied client address. Must run before the
		// request reaches the proxy in either branch below.
		sanitizeForwardedHeaders(r, cfg.trustedProxies)

		if r.Method != http.MethodPost || r.Body == nil {
			trackProxied()
			proxy.ServeHTTP(w, r)
			return
		}

		// A content-encoded body cannot be inspected without changing the
		// bytes the backend verifies against its HTTP Signature digest, so
		// reject it instead of forwarding something the filters never saw.
		// ActivityPub peers send uncompressed JSON.
		if ce := r.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(strings.TrimSpace(ce), "identity") {
			logger.Warn("unsupported request content-encoding", "encoding", ce, "path", r.URL.Path)
			trackError()
			recordError(r, "content_encoding")
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}

		// Reject on the declared size before taking a slot or reading anything.
		if r.ContentLength > cfg.maxBodyBytes {
			logger.Warn("request body too large", "declared", r.ContentLength, "max", cfg.maxBodyBytes, "path", r.URL.Path)
			trackError()
			recordError(r, "body_too_large")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}

		// Bound the number of bodies held in memory at once. The body and the
		// filter copies are several times MAX_BODY_BYTES, so unbounded
		// concurrency would let a few large requests exhaust the container.
		if !acquireSlot(slots, time.Second) {
			logger.Warn("too many concurrent requests", "path", r.URL.Path)
			trackError()
			recordError(r, "server_busy")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer releaseSlot(slots)

		bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cfg.maxBodyBytes))
		if cerr := r.Body.Close(); cerr != nil {
			logger.Debug("body close error", "err", cerr, "path", r.URL.Path)
		}
		if err != nil {
			// Fail closed — never forward a truncated/unreadable body.
			logger.Warn("failed to read body", "err", err, "path", r.URL.Path)
			trackError()
			recordError(r, "body_read")
			if isBodyTooLarge(err) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		reason, blocked, info := chain.CheckVerbose(bodyBytes, r)
		contentMentions := countMentions(info.Content)
		event := recvEvent{
			Time:       time.Now(),
			Status:     eventPassed,
			Type:       info.ActType,
			Actor:      info.Actor,
			Domain:     actorDomain(info.Actor),
			Path:       r.URL.Path,
			BodyLen:    len(bodyBytes),
			Mentions:   contentMentions,
			APMentions: info.APMentions,
			InReplyTo:  info.InReplyTo,
			Preview:    contentPreview(info.Content, statusPreviewRunes),
		}
		if blocked {
			event.Status = eventBlocked
			event.Reason = reason
			statusStore.record(event)
			// Message bodies may contain DMs or PII: log them at debug only.
			logger.Debug("blocked.body", "raw", string(bodyBytes))
			logger.Info("blocked",
				"method", r.Method,
				"path", r.URL.Path,
				"body_len", len(bodyBytes),
				"reason", reason,
				"actor", info.Actor,
				"type", info.ActType,
				"content_type", r.Header.Get("Content-Type"),
				"content_mentions", contentMentions,
				"ap_mentions", info.APMentions,
				"in_reply_to", info.InReplyTo,
				"target_mode", cfg.mentionTarget,
			)
			trackBlocked()
			w.WriteHeader(cfg.action)
			return
		}

		logger.Debug("passed.body", "raw", string(bodyBytes))
		logger.Info("passed",
			"method", r.Method,
			"path", r.URL.Path,
			"body_len", len(bodyBytes),
			"actor", info.Actor,
			"type", info.ActType,
			"content_type", r.Header.Get("Content-Type"),
			"content_mentions", contentMentions,
			"ap_mentions", info.APMentions,
			"in_reply_to", info.InReplyTo,
			"target_mode", cfg.mentionTarget,
		)
		r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))

		outcome := &proxyOutcome{}
		r = r.WithContext(context.WithValue(r.Context(), proxyOutcomeKey, outcome))
		trackProxied()
		proxy.ServeHTTP(w, r)

		// Record the request exactly once with the result of the proxy call.
		switch {
		case outcome.canceled:
			event.Status = eventCanceled
			event.Reason = "client_canceled"
		case outcome.failed:
			event.Status = eventError
			event.Reason = "proxy_error"
		}
		statusStore.record(event)
	})

	handler := metricsMiddleware(mux)

	addr := fmt.Sprintf(":%d", cfg.listenPort)
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       cfg.readTimeout,
		ReadHeaderTimeout: cfg.readTimeout,
		WriteTimeout:      cfg.writeTimeout,
		IdleTimeout:       cfg.idleTimeout,
		MaxHeaderBytes:    64 << 10,
	}

	// /metrics is served on a separate port so that request counters are
	// not exposed on the public inbox endpoint. Do not publish this port
	// outside the cluster.
	// The status page and /metrics share a private listener. Access is limited
	// to STATUS_ALLOWED_CIDRS so a LAN-only LoadBalancer cannot leak it.
	statusMux := http.NewServeMux()
	statusMux.HandleFunc("GET /{$}", statusStore.pageHandler)
	statusMux.HandleFunc("GET /status.json", statusStore.jsonHandler)
	statusMux.HandleFunc("GET /events", statusStore.eventsHandler)
	statusMux.HandleFunc("GET /static/status.js", statusJSHandler)
	statusMux.HandleFunc("GET /static/dads.css", staticCSSHandler(dadsCSS))
	statusMux.HandleFunc("GET /static/status.css", staticCSSHandler(statusCSS))
	statusMux.HandleFunc("GET /metrics", metricsHandler)
	statusHandler := statusAccessMiddleware(cfg.statusAllowed, cfg.trustedProxies, statusMux)
	metricsAddr := fmt.Sprintf(":%d", cfg.metricsPort)
	metricsSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           statusHandler,
		ReadTimeout:       cfg.readTimeout,
		ReadHeaderTimeout: cfg.readTimeout,
		WriteTimeout:      cfg.writeTimeout,
		IdleTimeout:       cfg.idleTimeout,
		MaxHeaderBytes:    64 << 10,
	}

	logger.Info("inbox-guard starting", "version", Version, "addr", addr, "backend", cfg.backend, "metrics_addr", metricsAddr)

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server error", "err", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	sig := <-quit
	logger.Info("shutdown signal received", "signal", sig.String())

	ctx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("server shutdown failed", "err", err)
		os.Exit(1)
	}
	if err := metricsSrv.Shutdown(ctx); err != nil {
		logger.Error("metrics server shutdown failed", "err", err)
		os.Exit(1)
	}
	logger.Info("server stopped gracefully")
}
