// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package apiconnect implements the experimental ConnectRPC-based
// Alertmanager API. It is always mounted alongside API v2. Connect and
// gRPC-Web use the version-neutral /api/ prefix, while native gRPC uses the
// server root. Each service is independently versioned (e.g. status.v3alpha); the
// package itself carries no umbrella version.
package apiconnect

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"
	"google.golang.org/protobuf/proto"

	silencev3alpha "github.com/prometheus/alertmanager/api/silence/v3alpha"
	"github.com/prometheus/alertmanager/api/silence/v3alpha/silencev3alphaconnect"
	statusv3alpha "github.com/prometheus/alertmanager/api/status/v3alpha"
	"github.com/prometheus/alertmanager/api/status/v3alpha/statusv3alphaconnect"
	"github.com/prometheus/alertmanager/cluster"
	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/silence"
)

// Options configures the Connect API.
type Options struct {
	// Silences provides the long-lived silence store. A nil value disables SilenceService.
	Silences *silence.Silences
	// Logger records API errors. A nil value disables logging.
	Logger *slog.Logger
	// Peer provides cluster status. A nil value disables clustering.
	Peer cluster.ClusterPeer
	// Registerer registers API metrics. A nil value keeps usable metrics without
	// registering them.
	Registerer prometheus.Registerer
	// UnaryConcurrency limits Connect unary RPCs independently. Non-positive
	// values use GOMAXPROCS or 8, whichever is larger.
	UnaryConcurrency int
	// StreamConcurrency limits Connect streams independently. Non-positive
	// values use GOMAXPROCS or 8, whichever is larger.
	StreamConcurrency int
	// UnaryTimeout limits Connect unary RPCs, including request reads.
	// Non-positive values disable the timeout.
	UnaryTimeout time.Duration
	// StreamIdleTimeout limits the time between messages on a Connect stream.
	// Non-positive values disable the timeout.
	StreamIdleTimeout time.Duration
	// StreamLifetime limits the total lifetime of a Connect stream.
	// Non-positive values disable the timeout.
	StreamLifetime time.Duration
	// ReadMaxBytes limits each incoming protobuf message. Non-positive values do
	// not set a limit.
	ReadMaxBytes int
	// SendMaxBytes limits each outgoing protobuf message. Non-positive values do
	// not set a limit.
	SendMaxBytes int
	// MaxRequestBodyBytes limits a unary request body before decoding.
	// Non-positive values do not set a limit.
	MaxRequestBodyBytes int64
}

type effectiveOptions struct {
	silences            *silence.Silences
	logger              *slog.Logger
	peer                cluster.ClusterPeer
	registerer          prometheus.Registerer
	unaryConcurrency    int
	streamConcurrency   int
	unaryTimeout        time.Duration
	streamIdleTimeout   time.Duration
	streamLifetime      time.Duration
	readMaxBytes        int
	sendMaxBytes        int
	maxRequestBodyBytes int64
}

func (o Options) resolve() effectiveOptions {
	logger := o.Logger
	if logger == nil {
		logger = promslog.NewNopLogger()
	}
	defaultConcurrency := max(runtime.GOMAXPROCS(0), 8)
	unaryConcurrency := o.UnaryConcurrency
	if unaryConcurrency < 1 {
		unaryConcurrency = defaultConcurrency
	}
	streamConcurrency := o.StreamConcurrency
	if streamConcurrency < 1 {
		streamConcurrency = defaultConcurrency
	}
	return effectiveOptions{
		silences:            o.Silences,
		logger:              logger,
		peer:                o.Peer,
		registerer:          o.Registerer,
		unaryConcurrency:    unaryConcurrency,
		streamConcurrency:   streamConcurrency,
		unaryTimeout:        max(o.UnaryTimeout, 0),
		streamIdleTimeout:   max(o.StreamIdleTimeout, 0),
		streamLifetime:      max(o.StreamLifetime, 0),
		readMaxBytes:        max(o.ReadMaxBytes, 0),
		sendMaxBytes:        max(o.SendMaxBytes, 0),
		maxRequestBodyBytes: max(o.MaxRequestBodyBytes, 0),
	}
}

type procedureDescriptor struct {
	path       string
	service    string
	procedure  string
	streamType connect.StreamType
	request    proto.Message
}

type serviceDescriptor struct {
	name       string
	procedures []procedureDescriptor
	handler    func(...connect.HandlerOption) (string, http.Handler)
}

type rpcMetrics struct {
	unaryInFlight       *prometheus.GaugeVec
	unaryLimitExceeded  *prometheus.CounterVec
	unaryDuration       *prometheus.HistogramVec
	unaryDeadlines      *prometheus.CounterVec
	streamInFlight      *prometheus.GaugeVec
	streamLimitExceeded *prometheus.CounterVec
	streamLifetime      *prometheus.HistogramVec
}

func newRPCMetrics(reg prometheus.Registerer) *rpcMetrics {
	labels := []string{"service", "procedure"}
	outcomeLabels := []string{"service", "procedure", "outcome"}
	metrics := &rpcMetrics{
		unaryInFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "alertmanager_api_connect_unary_requests_in_flight",
			Help: "Current number of admitted Connect API unary RPCs.",
		}, labels),
		unaryLimitExceeded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "alertmanager_api_connect_unary_concurrency_limit_exceeded_total",
			Help: "Total number of Connect API unary RPCs rejected because the concurrency limit was reached.",
		}, labels),
		unaryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "alertmanager_api_connect_unary_request_duration_seconds",
			Help:    "Duration of Connect API unary RPCs.",
			Buckets: prometheus.DefBuckets,
		}, outcomeLabels),
		unaryDeadlines: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "alertmanager_api_connect_unary_deadline_exceeded_total",
			Help: "Total number of Connect API unary RPCs whose configured server timeout expired, independent of the final RPC outcome.",
		}, labels),
		streamInFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "alertmanager_api_connect_stream_requests_in_flight",
			Help: "Current number of admitted Connect API streams.",
		}, labels),
		streamLimitExceeded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "alertmanager_api_connect_stream_concurrency_limit_exceeded_total",
			Help: "Total number of Connect API streams rejected because the concurrency limit was reached.",
		}, labels),
		streamLifetime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "alertmanager_api_connect_stream_lifetime_seconds",
			Help:    "Lifetime of Connect API streams.",
			Buckets: prometheus.ExponentialBuckets(1, 2, 14),
		}, outcomeLabels),
	}
	if reg != nil {
		reg.MustRegister(
			metrics.unaryInFlight,
			metrics.unaryLimitExceeded,
			metrics.unaryDuration,
			metrics.unaryDeadlines,
			metrics.streamInFlight,
			metrics.streamLimitExceeded,
			metrics.streamLifetime,
		)
	}
	return metrics
}

// API implements the ConnectRPC service handlers for the Connect API.
type API struct {
	silences        *silence.Silences
	logger          *slog.Logger
	now             func() time.Time
	peer            cluster.ClusterPeer
	uptime          time.Time
	admission       *admissionInterceptor
	validation      connect.UnaryInterceptorFunc
	peerSnapshotSem chan struct{}
	services        []serviceDescriptor
	procedures      map[string]procedureDescriptor
	readMaxBytes    int
	sendMaxBytes    int
	maxRequestBytes int64
	// Every RPC context is canceled together with shutdown, so Shutdown
	// reaches in-flight RPCs without tracking them.
	shutdown    context.Context
	stopAllRPCs context.CancelFunc

	configSnapshot atomic.Pointer[string]
}

// NewAPI returns a new Connect API handler. Peer may be nil when clustering
// is disabled.
func NewAPI(opts Options) *API {
	effective := opts.resolve()
	metrics := newRPCMetrics(effective.registerer)
	api := &API{
		silences:        effective.silences,
		logger:          effective.logger,
		now:             time.Now,
		peer:            effective.peer,
		uptime:          time.Now(),
		peerSnapshotSem: make(chan struct{}, 1),
		procedures:      make(map[string]procedureDescriptor),
		readMaxBytes:    effective.readMaxBytes,
		sendMaxBytes:    effective.sendMaxBytes,
		maxRequestBytes: effective.maxRequestBodyBytes,
	}
	api.shutdown, api.stopAllRPCs = context.WithCancel(context.Background())
	api.services = api.serviceDescriptors()
	var requests []proto.Message
	for _, service := range api.services {
		for _, procedure := range service.procedures {
			api.procedures[procedure.path] = procedure
			if procedure.request != nil {
				requests = append(requests, procedure.request)
			}
			labels := prometheus.Labels{"service": procedure.service, "procedure": procedure.procedure}
			if procedure.streamType == connect.StreamTypeUnary {
				metrics.unaryInFlight.With(labels)
				metrics.unaryLimitExceeded.With(labels)
				metrics.unaryDeadlines.With(labels)
			} else {
				metrics.streamInFlight.With(labels)
				metrics.streamLimitExceeded.With(labels)
			}
		}
	}
	api.validation = newValidationInterceptor(api.logger, requests...)
	api.admission = &admissionInterceptor{
		unary:             make(chan struct{}, effective.unaryConcurrency),
		streams:           make(chan struct{}, effective.streamConcurrency),
		unaryTimeout:      effective.unaryTimeout,
		streamIdleTimeout: effective.streamIdleTimeout,
		streamLifetime:    effective.streamLifetime,
		procedures:        api.procedures,
		metrics:           metrics,
	}
	return api
}

func procedure(service, name string, streamType connect.StreamType, request proto.Message) procedureDescriptor {
	return procedureDescriptor{
		path:       "/" + service + "/" + name,
		service:    service,
		procedure:  name,
		streamType: streamType,
		request:    request,
	}
}

func (api *API) serviceDescriptors() []serviceDescriptor {
	status := serviceDescriptor{
		name: statusv3alphaconnect.StatusServiceName,
		procedures: []procedureDescriptor{
			procedure(statusv3alphaconnect.StatusServiceName, "GetStatus", connect.StreamTypeUnary, &statusv3alpha.GetStatusRequest{}),
		},
		handler: func(opts ...connect.HandlerOption) (string, http.Handler) {
			return statusv3alphaconnect.NewStatusServiceHandler(api, opts...)
		},
	}
	services := []serviceDescriptor{status}
	if api.silences != nil {
		services = append(services, serviceDescriptor{
			name: silencev3alphaconnect.SilenceServiceName,
			procedures: []procedureDescriptor{
				procedure(silencev3alphaconnect.SilenceServiceName, "ListSilences", connect.StreamTypeUnary, &silencev3alpha.ListSilencesRequest{}),
			},
			handler: func(opts ...connect.HandlerOption) (string, http.Handler) {
				return silencev3alphaconnect.NewSilenceServiceHandler(api, opts...)
			},
		})
	}
	advertised := make([]string, 0, len(services))
	for _, service := range services {
		advertised = append(advertised, service.name)
	}
	checker := grpchealth.NewStaticChecker(advertised...)
	reflector := grpcreflect.NewStaticReflector(advertised...)
	return append(services,
		serviceDescriptor{
			name: grpchealth.HealthV1ServiceName,
			procedures: []procedureDescriptor{
				procedure(grpchealth.HealthV1ServiceName, "Check", connect.StreamTypeUnary, nil),
				procedure(grpchealth.HealthV1ServiceName, "Watch", connect.StreamTypeServer, nil),
			},
			handler: func(opts ...connect.HandlerOption) (string, http.Handler) {
				return grpchealth.NewHandler(checker, opts...)
			},
		},
		serviceDescriptor{
			name: grpcreflect.ReflectV1ServiceName,
			procedures: []procedureDescriptor{
				procedure(grpcreflect.ReflectV1ServiceName, "ServerReflectionInfo", connect.StreamTypeBidi, nil),
			},
			handler: func(opts ...connect.HandlerOption) (string, http.Handler) {
				return grpcreflect.NewHandlerV1(reflector, opts...)
			},
		},
		serviceDescriptor{
			name: grpcreflect.ReflectV1AlphaServiceName,
			procedures: []procedureDescriptor{
				procedure(grpcreflect.ReflectV1AlphaServiceName, "ServerReflectionInfo", connect.StreamTypeBidi, nil),
			},
			handler: func(opts ...connect.HandlerOption) (string, http.Handler) {
				return grpcreflect.NewHandlerV1Alpha(reflector, opts...)
			},
		},
	)
}

type rpcLifecycle struct {
	started      time.Time
	cancel       context.CancelCauseFunc
	writeTimeout time.Duration
	controller   *http.ResponseController
	mutex        sync.Mutex
	finished     bool
	decoded      atomic.Bool
	observed     atomic.Bool
}

func (l *rpcLifecycle) terminate(cause error) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.finished {
		return
	}
	l.cancel(cause)
	if l.controller == nil {
		return
	}
	now := time.Now()
	if !l.decoded.Load() {
		_ = l.controller.SetReadDeadline(now)
	}
	if l.writeTimeout > 0 {
		_ = l.controller.SetWriteDeadline(now.Add(l.writeTimeout))
	}
}

func (l *rpcLifecycle) setReadDeadline(deadline time.Time) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.finished || l.controller == nil {
		return
	}
	_ = l.controller.SetReadDeadline(deadline)
}

func (l *rpcLifecycle) stop() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.finished = true
}

type streamStateContextKey struct{}

// streamState enforces the idle timeout and the lifetime of a stream with
// connection deadlines. Both the read and the write deadline are pushed: on
// HTTP/2 only an expired write deadline cancels the request, on HTTP/1 only
// an expired read deadline does.
type streamState struct {
	started    time.Time
	controller *http.ResponseController
	idle       time.Duration
	lifetime   time.Time
	// Unix nanoseconds of the last pushed deadline. Bidirectional handlers may
	// send and receive on different goroutines.
	deadline atomic.Int64
	observed atomic.Bool
}

func (s *streamState) push(now time.Time) {
	deadline := s.lifetime
	if s.idle > 0 && (deadline.IsZero() || now.Add(s.idle).Before(deadline)) {
		deadline = now.Add(s.idle)
	}
	if deadline.IsZero() || s.controller == nil {
		return
	}
	s.deadline.Store(deadline.UnixNano())
	_ = s.controller.SetReadDeadline(deadline)
	_ = s.controller.SetWriteDeadline(deadline)
}

// The handler clears the deadlines before it returns. The end of the response,
// such as the final HTTP/1 chunk or the HTTP/2 trailers, is written by net/http
// after that, and a pushed deadline about to expire would cut it off.
func (s *streamState) clear() {
	if s.deadline.Load() == 0 {
		return
	}
	_ = s.controller.SetReadDeadline(time.Time{})
	_ = s.controller.SetWriteDeadline(time.Time{})
}

func (s *streamState) expired(now time.Time) bool {
	last := s.deadline.Load()
	return (last != 0 && now.UnixNano() >= last) || (!s.lifetime.IsZero() && !now.Before(s.lifetime))
}

type deadlineConn struct {
	connect.StreamingHandlerConn
	state *streamState
}

func (c *deadlineConn) Receive(message any) error {
	err := c.StreamingHandlerConn.Receive(message)
	if err == nil {
		c.state.push(time.Now())
	}
	return err
}

func (c *deadlineConn) Send(message any) error {
	err := c.StreamingHandlerConn.Send(message)
	if err == nil {
		c.state.push(time.Now())
	}
	return err
}

type unaryRequestStateContextKey struct{}

type unaryTimeoutError struct{}

func (unaryTimeoutError) Error() string {
	return "configured Connect unary timeout expired"
}

type unaryRequestState struct {
	started   time.Time
	lifecycle *rpcLifecycle
	observed  atomic.Bool
}

func withUnaryRequestState(ctx context.Context, state *unaryRequestState) context.Context {
	return context.WithValue(ctx, unaryRequestStateContextKey{}, state)
}

func unaryRequestStateFromContext(ctx context.Context) *unaryRequestState {
	state, ok := ctx.Value(unaryRequestStateContextKey{}).(*unaryRequestState)
	if !ok || state == nil {
		panic("missing Connect unary request state")
	}
	return state
}

// admissionInterceptor gives unary RPCs and streams independent capacity so
// slow Connect clients cannot consume the API v2 GET request allowance.
type admissionInterceptor struct {
	unary             chan struct{}
	streams           chan struct{}
	unaryTimeout      time.Duration
	streamIdleTimeout time.Duration
	streamLifetime    time.Duration
	procedures        map[string]procedureDescriptor
	metrics           *rpcMetrics
}

func (i *admissionInterceptor) descriptor(path string) procedureDescriptor {
	if procedure, ok := i.procedures[path]; ok {
		return procedure
	}
	panic("missing Connect procedure descriptor for " + path)
}

func (i *admissionInterceptor) enter(desc procedureDescriptor) (func(), error) {
	labels := prometheus.Labels{"service": desc.service, "procedure": desc.procedure}
	if desc.streamType == connect.StreamTypeUnary {
		select {
		case i.unary <- struct{}{}:
			i.metrics.unaryInFlight.With(labels).Inc()
			return func() {
				<-i.unary
				i.metrics.unaryInFlight.With(labels).Dec()
			}, nil
		default:
			i.metrics.unaryLimitExceeded.With(labels).Inc()
			return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("maximum concurrent unary RPCs reached"))
		}
	}
	select {
	case i.streams <- struct{}{}:
		i.metrics.streamInFlight.With(labels).Inc()
		return func() {
			<-i.streams
			i.metrics.streamInFlight.With(labels).Dec()
		}, nil
	default:
		i.metrics.streamLimitExceeded.With(labels).Inc()
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("maximum concurrent streams reached"))
	}
}

func (i *admissionInterceptor) observe(desc procedureDescriptor, started time.Time, err error) {
	outcome := "ok"
	if err != nil {
		outcome = connect.CodeOf(err).String()
	}
	labels := prometheus.Labels{"service": desc.service, "procedure": desc.procedure, "outcome": outcome}
	if desc.streamType == connect.StreamTypeUnary {
		i.metrics.unaryDuration.With(labels).Observe(time.Since(started).Seconds())
		return
	}
	i.metrics.streamLifetime.With(labels).Observe(time.Since(started).Seconds())
}

// observeStream records a stream whose deadline passed as deadline_exceeded
// whatever it returned. Handlers such as health Watch return nil once their
// context ends.
func (i *admissionInterceptor) observeStream(desc procedureDescriptor, state *streamState, err error) {
	if state.expired(time.Now()) {
		err = connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	i.observe(desc, state.started, err)
	state.observed.Store(true)
}

func internalError(ctx context.Context, logger *slog.Logger, message string, cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return normalizeContextError(ctx, cause)
	}
	logger.ErrorContext(ctx, message, "err", cause)
	return connect.NewError(connect.CodeInternal, errors.New(message))
}

func normalizeContextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if connect.CodeOf(err) != connect.CodeUnknown {
		return err
	}
	cause := context.Cause(ctx)
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(cause, context.DeadlineExceeded), errors.Is(cause, unaryTimeoutError{}):
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	case errors.Is(err, context.Canceled), errors.Is(cause, context.Canceled):
		return connect.NewError(connect.CodeCanceled, context.Canceled)
	default:
		return err
	}
}

func (i *admissionInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		desc := i.descriptor(req.Spec().Procedure)
		state := unaryRequestStateFromContext(ctx)
		state.lifecycle.decoded.Store(true)
		state.lifecycle.setReadDeadline(time.Time{})
		var response connect.AnyResponse
		err := ctx.Err()
		if err == nil {
			response, err = next(ctx, req)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			response = nil
		} else if response != nil {
			response.Header().Set("Cache-Control", "no-store")
		}
		err = normalizeContextError(ctx, err)
		i.observe(desc, state.started, err)
		state.observed.Store(true)
		state.lifecycle.observed.Store(true)
		return response, err
	}
}

func (i *admissionInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *admissionInterceptor) unaryContext(ctx context.Context, controller *http.ResponseController) (context.Context, *rpcLifecycle, func()) {
	baseCtx, cancel := context.WithCancelCause(ctx)
	lifecycle := &rpcLifecycle{
		started:      time.Now(),
		cancel:       cancel,
		writeTimeout: i.unaryTimeout,
		controller:   controller,
	}
	unaryCtx := baseCtx
	var timeoutCancel context.CancelFunc
	var stopTimeout func() bool
	if i.unaryTimeout > 0 {
		unaryCtx, timeoutCancel = context.WithTimeoutCause(baseCtx, i.unaryTimeout, unaryTimeoutError{})
		stopTimeout = context.AfterFunc(unaryCtx, func() {
			if errors.Is(context.Cause(unaryCtx), unaryTimeoutError{}) {
				lifecycle.terminate(unaryTimeoutError{})
			}
		})
		if deadline, ok := unaryCtx.Deadline(); ok {
			lifecycle.setReadDeadline(deadline)
		}
	}
	return unaryCtx, lifecycle, func() {
		if stopTimeout != nil {
			stopTimeout()
		}
		lifecycle.stop()
		if timeoutCancel != nil {
			timeoutCancel()
		}
		cancel(context.Canceled)
	}
}

// streamContext puts the lifetime on the context as well, which ends handlers
// that wait without any I/O.
func (i *admissionInterceptor) streamContext(ctx context.Context, controller *http.ResponseController) (context.Context, *streamState, context.CancelFunc) {
	state := &streamState{started: time.Now(), controller: controller, idle: i.streamIdleTimeout}
	cancel := context.CancelFunc(func() {})
	if i.streamLifetime > 0 {
		state.lifetime = state.started.Add(i.streamLifetime)
		ctx, cancel = context.WithDeadline(ctx, state.lifetime)
	}
	state.push(state.started)
	return context.WithValue(ctx, streamStateContextKey{}, state), state, cancel
}

func (i *admissionInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		desc := i.descriptor(conn.Spec().Procedure)
		state, ok := ctx.Value(streamStateContextKey{}).(*streamState)
		if !ok {
			release, err := i.enter(desc)
			if err != nil {
				return err
			}
			defer release()
			var cancel context.CancelFunc
			ctx, state, cancel = i.streamContext(ctx, nil)
			defer cancel()
		}
		if state.idle > 0 && state.controller != nil {
			conn = &deadlineConn{StreamingHandlerConn: conn, state: state}
		}
		err := normalizeContextError(ctx, next(ctx, conn))
		i.observeStream(desc, state, err)
		return err
	}
}

// Shutdown rejects new RPCs and cancels the context of every active RPC. It
// leaves connections alone, so a handler that ignores cancellation, such as
// one blocked reading from a stalled client, runs until the HTTP server
// closes its connection.
func (api *API) Shutdown() {
	api.stopAllRPCs()
}

// Update swaps in the currently loaded configuration. It is safe for
// concurrent use with the RPC handlers.
func (api *API) Update(cfg *config.Config) {
	if cfg == nil {
		api.configSnapshot.Store(nil)
		return
	}
	original := cfg.String()
	api.configSnapshot.Store(&original)
}

// Handler returns an http.Handler serving every ConnectRPC service exposed
// by the Connect API: the versioned application services, the gRPC Health
// Checking Protocol (grpc.health.v1.Health), and gRPC server reflection
// (v1 and v1alpha, for tools such as grpcurl). Procedures are
// fully-qualified, so the returned handler is mounted at a single prefix.
func (api *API) Handler(opts ...connect.HandlerOption) http.Handler {
	return api.buildHandler(opts...)
}

// Procedures returns the fully-qualified URL paths for every procedure
// registered by Handler. Callers use it to bound metric and trace labels.
// Handler rejects every request path that is not in this list.
func (api *API) Procedures() []string {
	procedures := make([]string, 0, len(api.procedures))
	for _, service := range api.services {
		for _, procedure := range service.procedures {
			procedures = append(procedures, procedure.path)
		}
	}
	return procedures
}

func writeConnectError(w http.ResponseWriter, r *http.Request, errorWriter *connect.ErrorWriter, err error) {
	controller := http.NewResponseController(w)
	if err := controller.EnableFullDuplex(); err != nil && r.ProtoMajor < 2 {
		w.Header().Set("Connection", "close")
	}
	_ = errorWriter.Write(w, r, err)
	_ = controller.Flush()
}

func (api *API) controlHandler(next http.Handler, errorWriter *connect.ErrorWriter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		desc, ok := api.procedures[r.URL.Path]
		if !ok {
			writeConnectError(w, r, errorWriter, connect.NewError(connect.CodeUnimplemented, errors.New("unknown Connect procedure")))
			return
		}
		if api.shutdown.Err() != nil {
			writeConnectError(w, r, errorWriter, connect.NewError(connect.CodeUnavailable, errors.New("connect API is shutting down")))
			return
		}
		release, err := api.admission.enter(desc)
		if err != nil {
			writeConnectError(w, r, errorWriter, err)
			return
		}
		defer release()

		// An RPC that passes the check above while Shutdown runs is
		// canceled right away, because AfterFunc fires immediately on a
		// context that is already done.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(api.shutdown, cancel)()

		controller := http.NewResponseController(w)
		if desc.streamType != connect.StreamTypeUnary {
			ctx, state, cancelLifetime := api.admission.streamContext(ctx, controller)
			defer cancelLifetime()
			defer state.clear()
			defer func() {
				if !state.observed.Load() {
					api.admission.observeStream(desc, state, normalizeContextError(ctx, errors.New("rpc ended before handler execution")))
				}
			}()
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		ctx, lifecycle, cleanup := api.admission.unaryContext(ctx, controller)
		defer cleanup()

		state := &unaryRequestState{started: lifecycle.started, lifecycle: lifecycle}
		ctx = withUnaryRequestState(ctx, state)
		defer func() {
			if !state.observed.Load() {
				err := normalizeContextError(ctx, errors.New("rpc ended before handler execution"))
				api.admission.observe(desc, state.started, err)
			}
		}()
		defer func() {
			if errors.Is(context.Cause(ctx), unaryTimeoutError{}) {
				api.admission.metrics.unaryDeadlines.With(prometheus.Labels{"service": desc.service, "procedure": desc.procedure}).Inc()
			}
		}()
		defer func() {
			if ctx.Err() == nil {
				lifecycle.setReadDeadline(time.Time{})
			}
		}()

		handler := next
		if api.maxRequestBytes > 0 {
			handler = http.MaxBytesHandler(handler, api.maxRequestBytes)
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

// buildHandler registers every ConnectRPC service on a fresh mux.
func (api *API) buildHandler(opts ...connect.HandlerOption) http.Handler {
	opts = append([]connect.HandlerOption{
		connect.WithReadMaxBytes(api.readMaxBytes),
		connect.WithSendMaxBytes(api.sendMaxBytes),
		connect.WithInterceptors(api.admission, api.validation),
	}, opts...)

	mux := http.NewServeMux()
	for _, service := range api.services {
		path, handler := service.handler(opts...)
		if path != "/"+service.name+"/" {
			panic("Connect service descriptor and handler path disagree")
		}
		mux.Handle(path, handler)
	}
	return api.controlHandler(mux, connect.NewErrorWriter(opts...))
}
