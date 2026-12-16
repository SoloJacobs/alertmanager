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

package apiconnect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	silencev3alpha "github.com/prometheus/alertmanager/api/silence/v3alpha"
	"github.com/prometheus/alertmanager/api/silence/v3alpha/silencev3alphaconnect"
	statusv3alpha "github.com/prometheus/alertmanager/api/status/v3alpha"
	"github.com/prometheus/alertmanager/api/status/v3alpha/statusv3alphaconnect"
	"github.com/prometheus/alertmanager/config"
)

func TestUnaryDeadlines(t *testing.T) {
	t.Parallel()

	const timeout = 300 * time.Millisecond

	t.Run("ends an RPC whose client never reads the response at the timeout", func(t *testing.T) {
		t.Parallel()

		for _, transport := range nonReadingTransports {
			t.Run(transport.name, func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{UnaryTimeout: timeout})
				// Far more than the socket buffers and the HTTP/2 window hold.
				api.Update(&config.Config{Templates: []string{strings.Repeat("x", 16<<20)}})
				srv := newTestServer(t, api.Handler(), true)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+statusv3alphaconnect.StatusServiceGetStatusProcedure, http.NoBody)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/proto")
				// The repeated template would compress to a few kilobytes.
				req.Header.Set("Accept-Encoding", "identity")

				started := time.Now()
				resp, err := transport.client(t).Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				requireUnaryExpiredAndReleased(t, api)
				elapsed := time.Since(started)
				require.GreaterOrEqual(t, elapsed, timeout)
				require.Less(t, elapsed, 2*timeout)
			})
		}
	})

	t.Run("ends an RPC whose client stalls the request at the timeout", func(t *testing.T) {
		t.Parallel()

		for _, transport := range testTransports {
			t.Run(transport.name, func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{UnaryTimeout: timeout})
				api.Update(&config.Config{})
				srv := newTestServer(t, api.Handler(), true)
				reader, writer := io.Pipe()
				t.Cleanup(func() { _ = writer.Close() })
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+statusv3alphaconnect.StatusServiceGetStatusProcedure, reader)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/proto")

				started := time.Now()
				go func() {
					if resp, err := transport.client(t, srv).Do(req); err == nil {
						_ = resp.Body.Close()
					}
				}()
				requireUnaryExpiredAndReleased(t, api)
				require.GreaterOrEqual(t, time.Since(started), timeout)
			})
		}
	})

	t.Run("lets a shorter client deadline win", func(t *testing.T) {
		t.Parallel()

		for _, transport := range testTransports {
			t.Run(transport.name, func(t *testing.T) {
				t.Parallel()

				peer := newBlockingPeer(t)
				api := NewAPI(Options{Peer: peer, UnaryTimeout: time.Hour})
				api.Update(&config.Config{})
				srv := newTestServer(t, api.Handler(), true)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+statusv3alphaconnect.StatusServiceGetStatusProcedure, http.NoBody)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/proto")
				// A client context deadline would also cancel the request at the
				// same instant, so only the header carries the client deadline.
				req.Header.Set("Connect-Timeout-Ms", strconv.Itoa(int(timeout.Milliseconds())))

				resp, err := transport.client(t, srv).Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				var body struct {
					Code string `json:"code"`
				}
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
				require.Equal(t, connect.CodeDeadlineExceeded.String(), body.Code)
				labels := prometheus.Labels{"service": statusv3alphaconnect.StatusServiceName, "procedure": "GetStatus"}
				observer := api.admission.metrics.unaryDuration.MustCurryWith(labels).WithLabelValues(connect.CodeDeadlineExceeded.String())
				require.Eventually(t, func() bool {
					return len(api.admission.unary) == 0 && sampleCount(t, observer) == 1
				}, waitTimeout, pollInterval)
				require.Zero(t, testutil.ToFloat64(api.admission.metrics.unaryDeadlines.With(labels)))
			})
		}
	})

	t.Run("leaves no deadline on a reused HTTP/1 connection", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{UnaryTimeout: timeout})
		api.Update(&config.Config{})
		srv := newTestServer(t, api.Handler(), false)
		var conns, reused atomic.Int32
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			conns.Add(1)
			if info.Reused {
				reused.Add(1)
			}
		}})
		client := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL)

		_, err := client.GetStatus(ctx, connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.NoError(t, err)
		time.Sleep(2 * timeout)
		_, err = client.GetStatus(ctx, connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.NoError(t, err)
		require.Equal(t, int32(2), conns.Load())
		require.Equal(t, int32(1), reused.Load())
	})

	t.Run("sends and records handler errors with their codes", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name string
			err  error
			want connect.Code
		}{
			{name: "wrapped cancellation", err: fmt.Errorf("query: %w", context.Canceled), want: connect.CodeCanceled},
			{name: "deadline", err: context.DeadlineExceeded, want: connect.CodeDeadlineExceeded},
			{name: "coded context error", err: connect.NewError(connect.CodeInvalidArgument, context.Canceled), want: connect.CodeInvalidArgument},
			{name: "uncoded", err: errors.New("failed"), want: connect.CodeUnknown},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{})
				interceptor := connect.UnaryInterceptorFunc(func(connect.UnaryFunc) connect.UnaryFunc {
					return func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
						return nil, tc.err
					}
				})
				srv := newTestServer(t, api.Handler(connect.WithInterceptors(interceptor)), false)

				_, err := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL).GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
				require.Equal(t, tc.want, connect.CodeOf(err))
				observer := api.admission.metrics.unaryDuration.WithLabelValues(statusv3alphaconnect.StatusServiceName, "GetStatus", tc.want.String())
				require.Equal(t, uint64(1), sampleCount(t, observer))
			})
		}
	})
}

func sampleCount(t *testing.T, observer prometheus.Observer) uint64 {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, observer.(prometheus.Metric).Write(&metric))
	return metric.GetHistogram().GetSampleCount()
}

var nonReadingTransports = []struct {
	name   string
	client func(t *testing.T) *http.Client
}{
	{name: "HTTP/1.1", client: func(t *testing.T) *http.Client {
		var dialer net.Dialer
		transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err == nil {
				_ = conn.(*net.TCPConn).SetReadBuffer(4 << 10)
			}
			return conn, err
		}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport}
	}},
	{name: "h2", client: func(t *testing.T) *http.Client {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		transport := &http.Transport{Protocols: protocols, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 1 << 10}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport}
	}},
}

// requireUnaryExpiredAndReleased requires one GetStatus RPC counted as
// exceeding the server's unary timeout and the unary capacity to be released.
func requireUnaryExpiredAndReleased(t *testing.T, api *API) {
	t.Helper()
	labels := prometheus.Labels{"service": statusv3alphaconnect.StatusServiceName, "procedure": "GetStatus"}
	require.Eventually(t, func() bool {
		return len(api.admission.unary) == 0 && testutil.ToFloat64(api.admission.metrics.unaryDeadlines.With(labels)) == 1
	}, waitTimeout, pollInterval)
}

func TestStreamDeadlines(t *testing.T) {
	t.Parallel()

	const idle = 300 * time.Millisecond
	const reflectionInfo = "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"

	t.Run("ends a waiting Watch after the idle timeout", func(t *testing.T) {
		t.Parallel()

		for _, transport := range testTransports {
			t.Run(transport.name, func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{StreamIdleTimeout: idle})
				srv := newTestServer(t, api.Handler(), true)

				started := time.Now()
				stream := grpchealth.NewClient(transport.client(t, srv), srv.URL).Watch(t.Context(), &grpchealth.CheckRequest{})
				require.NoError(t, requireRecv(t, stream, waitTimeout).Err)
				requireClosed(t, stream, waitTimeout)
				require.GreaterOrEqual(t, time.Since(started), idle)
				requireStreamExpiredAndReleased(t, api, grpchealth.HealthV1ServiceName, "Watch")
			})
		}
	})

	t.Run("ends a waiting Watch at the lifetime without connection deadlines", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamLifetime: idle})
		// A connect+json envelope around an empty CheckRequest.
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/"+grpchealth.HealthV1ServiceName+"/Watch", bytes.NewReader([]byte{0, 0, 0, 0, 2, '{', '}'}))
		request.Header.Set("Content-Type", "application/connect+json")
		done := make(chan struct{})

		started := time.Now()
		// A ResponseRecorder supports no deadlines, so only the context can end
		// the handler.
		go func() {
			defer close(done)
			api.Handler().ServeHTTP(httptest.NewRecorder(), request)
		}()
		requireClosed(t, done, waitTimeout)
		require.GreaterOrEqual(t, time.Since(started), idle)
		requireStreamExpiredAndReleased(t, api, grpchealth.HealthV1ServiceName, "Watch")
	})

	t.Run("ends a stream whose client stops sending after the idle timeout", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamIdleTimeout: idle})
		srv := newTestServer(t, api.Handler(), true)

		started := time.Now()
		writer, done := startRawStream(t, newH2CClient(t, 0), srv.URL+reflectionInfo, true)
		// An incomplete message header, so the handler never receives a message.
		_, err := writer.Write([]byte{0})
		require.NoError(t, err)
		requireClosed(t, done, waitTimeout)
		require.GreaterOrEqual(t, time.Since(started), idle)
		requireStreamExpiredAndReleased(t, api, grpcreflect.ReflectV1ServiceName, "ServerReflectionInfo")
	})

	t.Run("ends a stream whose client stops reading after the idle timeout", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamIdleTimeout: idle})
		srv := newTestServer(t, api.Handler(), true)
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		// A small window blocks the handler in Send once the client stops
		// reading.
		transport := &http.Transport{Protocols: protocols, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 1 << 10}}
		t.Cleanup(transport.CloseIdleConnections)

		started := time.Now()
		writer, _ := startRawStream(t, &http.Client{Transport: transport}, srv.URL+reflectionInfo, false)
		// Framed ListServices requests, each answered with a few hundred bytes.
		listServices := []byte{0, 0, 0, 0, 2, 0x3a, 0}
		go func() { _, _ = writer.Write(bytes.Repeat(listServices, 1000)) }()
		requireStreamExpiredAndReleased(t, api, grpcreflect.ReflectV1ServiceName, "ServerReflectionInfo")
		require.GreaterOrEqual(t, time.Since(started), idle)
	})

	t.Run("ends a stream at the lifetime while messages keep flowing", func(t *testing.T) {
		t.Parallel()

		const lifetime = 3 * idle
		api := NewAPI(Options{StreamIdleTimeout: idle, StreamLifetime: lifetime})
		srv := newTestServer(t, api.Handler(), true)
		stream := grpcreflect.NewClient(newH2CClient(t, 0), srv.URL).NewStream(t.Context())

		started := time.Now()
		var err error
		for err == nil && time.Since(started) < waitTimeout {
			_, err = stream.ListServices()
			time.Sleep(idle / 6)
		}
		require.Error(t, err)
		require.GreaterOrEqual(t, time.Since(started), lifetime)
		requireStreamExpiredAndReleased(t, api, grpcreflect.ReflectV1ServiceName, "ServerReflectionInfo")
	})

	t.Run("leaves no deadline on a reused HTTP/1 connection", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamIdleTimeout: idle})
		api.Update(&config.Config{})
		srv := newTestServer(t, api.Handler(), false)
		var conns, reused atomic.Int32
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			conns.Add(1)
			if info.Reused {
				reused.Add(1)
			}
		}})

		// The unknown service ends the stream before any message is sent,
		// leaving only the deadline pushed at its start.
		event := requireRecv(t, grpchealth.NewClient(srv.Client(), srv.URL).Watch(ctx, &grpchealth.CheckRequest{Service: "unknown"}), waitTimeout)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(event.Err))
		time.Sleep(2 * idle)
		_, err := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL).GetStatus(ctx, connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.NoError(t, err)
		require.Equal(t, int32(2), conns.Load())
		require.Equal(t, int32(1), reused.Load())
	})
}

// startRawStream opens a gRPC stream to url whose request body is written
// through the returned pipe. With read set, the response body is drained and
// done is closed once it ends. Otherwise done is closed once the response
// headers or an error arrived.
func startRawStream(t *testing.T, client *http.Client, url string, read bool) (*io.PipeWriter, <-chan struct{}) {
	t.Helper()
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, reader)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/grpc")
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := client.Do(req)
		if err != nil || !read {
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	return writer, done
}

var testTransports = []struct {
	name   string
	client func(t *testing.T, srv *httptest.Server) *http.Client
}{
	{name: "HTTP/1.1", client: func(_ *testing.T, srv *httptest.Server) *http.Client { return srv.Client() }},
	{name: "h2", client: func(t *testing.T, _ *httptest.Server) *http.Client { return newH2CClient(t, 0) }},
}

// requireStreamExpiredAndReleased requires one deadline_exceeded stream
// observation and the stream capacity to be released.
func requireStreamExpiredAndReleased(t *testing.T, api *API, service, procedure string) {
	t.Helper()
	observer := api.admission.metrics.streamLifetime.WithLabelValues(service, procedure, connect.CodeDeadlineExceeded.String())
	require.Eventually(t, func() bool {
		var metric dto.Metric
		require.NoError(t, observer.(prometheus.Metric).Write(&metric))
		return len(api.admission.streams) == 0 && metric.GetHistogram().GetSampleCount() == 1
	}, waitTimeout, pollInterval)
}

func TestShutdown(t *testing.T) {
	t.Parallel()

	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			t.Parallel()

			t.Run("ends waiting streams and in-flight unary RPCs", func(t *testing.T) {
				t.Parallel()

				peer := newBlockingPeer(t)
				api := NewAPI(Options{Peer: peer})
				api.Update(&config.Config{})
				srv := newTestServer(t, api.Handler(), true)
				client := transport.client(t, srv)

				stream := grpchealth.NewClient(client, srv.URL).Watch(t.Context(), &grpchealth.CheckRequest{})
				require.NoError(t, requireRecv(t, stream, waitTimeout).Err)

				unary := make(chan error, 1)
				go func() {
					_, err := statusv3alphaconnect.NewStatusServiceClient(client, srv.URL).GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
					unary <- err
				}()
				requireClosed(t, peer.entered, waitTimeout)

				api.Shutdown()
				require.Equal(t, connect.CodeCanceled, connect.CodeOf(requireRecv(t, unary, waitTimeout)))
				// Watch ends cleanly on cancellation. An error here means
				// Shutdown broke the connection instead.
			drain:
				for ended := time.After(waitTimeout); ; {
					select {
					case event, ok := <-stream:
						if !ok {
							break drain
						}
						require.NoError(t, event.Err)
					case <-ended:
						t.Fatal("stream did not end after Shutdown")
					}
				}
				require.Eventually(t, func() bool {
					return len(api.admission.unary) == 0 && len(api.admission.streams) == 0
				}, waitTimeout, pollInterval)
			})

			t.Run("rejects RPCs arriving afterwards", func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{})
				api.Update(&config.Config{})
				srv := newTestServer(t, api.Handler(), true)
				client := transport.client(t, srv)
				api.Shutdown()

				rejected := []connect.Code{connect.CodeUnavailable, connect.CodeCanceled}
				_, err := statusv3alphaconnect.NewStatusServiceClient(client, srv.URL).GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
				require.Contains(t, rejected, connect.CodeOf(err))
				event := requireRecv(t, grpchealth.NewClient(client, srv.URL).Watch(t.Context(), &grpchealth.CheckRequest{}), waitTimeout)
				require.Contains(t, rejected, connect.CodeOf(event.Err))
			})
		})
	}
}

func TestConnectAPI(t *testing.T) {
	t.Parallel()

	t.Run("pins registered procedures", func(t *testing.T) {
		t.Parallel()

		require.Equal(t, []string{
			"/status.v3alpha.StatusService/GetStatus",
			"/silence.v3alpha.SilenceService/ListSilences",
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
			"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
			"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo",
		}, newSilenceListAPI(t).Procedures())
	})

	t.Run("omits SilenceService without a store", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{})
		require.NotContains(t, api.Procedures(), silencev3alphaconnect.SilenceServiceListSilencesProcedure)
		srv := newTestServer(t, api.Handler(), false)
		client := silencev3alphaconnect.NewSilenceServiceClient(srv.Client(), srv.URL)
		_, err := client.ListSilences(t.Context(), connect.NewRequest(&silencev3alpha.ListSilencesRequest{}))
		require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
		_, err = grpchealth.NewClient(srv.Client(), srv.URL).Check(t.Context(), &grpchealth.CheckRequest{Service: silencev3alphaconnect.SilenceServiceName})
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})

	t.Run("rejects unregistered reflection procedures", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamConcurrency: 1})
		srv := newTestServer(t, api.Handler(), true)
		client := newH2CClient(t, 5*time.Second)

		for _, service := range []string{grpcreflect.ReflectV1ServiceName, grpcreflect.ReflectV1AlphaServiceName} {
			t.Run(service, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/"+service+"/Unknown", http.NoBody)
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/grpc")
				req.Header.Set("TE", "trailers")
				resp, err := client.Do(req)
				require.NoError(t, err)
				require.Equal(t, 2, resp.ProtoMajor)
				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, strconv.Itoa(int(connect.CodeUnimplemented)), resp.Trailer.Get("Grpc-Status"))
				require.Eventually(t, func() bool { return len(api.admission.streams) == 0 }, waitTimeout, pollInterval)
			})
		}
	})

	t.Run("allows unlimited message and request body sizes for non-positive values", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name string
			opts Options
		}{
			{name: "zero", opts: Options{}},
			{name: "negative", opts: Options{
				ReadMaxBytes:        -1,
				SendMaxBytes:        -1,
				MaxRequestBodyBytes: -1,
				UnaryTimeout:        -time.Second,
				StreamIdleTimeout:   -time.Second,
				StreamLifetime:      -time.Second,
			}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				api := NewAPI(tc.opts)
				require.Zero(t, api.readMaxBytes)
				require.Zero(t, api.sendMaxBytes)
				require.Zero(t, api.maxRequestBytes)
				require.Zero(t, api.admission.unaryTimeout)
				require.Zero(t, api.admission.streamIdleTimeout)
				require.Zero(t, api.admission.streamLifetime)
			})
		}
	})

	t.Run("panics on duplicate metric registration", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		NewAPI(Options{Registerer: reg})
		require.Panics(t, func() { NewAPI(Options{Registerer: reg}) })
	})

	t.Run("initializes admission metrics", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		NewAPI(Options{Registerer: reg})

		families, err := reg.Gather()
		require.NoError(t, err)
		expected := map[string]int{
			"alertmanager_api_connect_unary_requests_in_flight":                2,
			"alertmanager_api_connect_unary_concurrency_limit_exceeded_total":  2,
			"alertmanager_api_connect_unary_deadline_exceeded_total":           2,
			"alertmanager_api_connect_stream_requests_in_flight":               3,
			"alertmanager_api_connect_stream_concurrency_limit_exceeded_total": 3,
		}
		counts := map[string]int{}
		for _, family := range families {
			if _, ok := expected[family.GetName()]; !ok {
				continue
			}
			counts[family.GetName()] = len(family.GetMetric())
			for _, metric := range family.GetMetric() {
				if metric.GetGauge() != nil {
					require.Zero(t, metric.GetGauge().GetValue())
				} else {
					require.Zero(t, metric.GetCounter().GetValue())
				}
			}
		}
		require.Equal(t, expected, counts)
	})

	t.Run("registers bounded unary lifecycle metrics", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		api := NewAPI(Options{Registerer: reg})
		api.Update(&config.Config{})
		srv := newTestServer(t, api.Handler(), false)
		client := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL)

		_, err := client.GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.NoError(t, err)
		families, err := reg.Gather()
		require.NoError(t, err)

		var labels map[string]string
		for _, family := range families {
			if family.GetName() != "alertmanager_api_connect_unary_request_duration_seconds" {
				continue
			}
			labels = map[string]string{}
			for _, pair := range family.GetMetric()[0].GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
		}
		require.Equal(t, map[string]string{
			"outcome":   "ok",
			"procedure": "GetStatus",
			"service":   statusv3alphaconnect.StatusServiceName,
		}, labels)
	})

	t.Run("observes errors from caller interceptors", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		api := NewAPI(Options{Registerer: reg})
		api.Update(&config.Config{})
		interceptor := connect.UnaryInterceptorFunc(func(connect.UnaryFunc) connect.UnaryFunc {
			return func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied"))
			}
		})
		srv := newTestServer(t, api.Handler(connect.WithInterceptors(interceptor)), false)
		client := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL)

		_, err := client.GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		families, err := reg.Gather()
		require.NoError(t, err)

		var outcome string
		for _, family := range families {
			if family.GetName() != "alertmanager_api_connect_unary_request_duration_seconds" {
				continue
			}
			for _, pair := range family.GetMetric()[0].GetLabel() {
				if pair.GetName() == "outcome" {
					outcome = pair.GetValue()
				}
			}
		}
		require.Equal(t, connect.CodePermissionDenied.String(), outcome)
	})
}

func TestRPCAdmission(t *testing.T) {
	t.Parallel()

	t.Run("rejects canceled unary requests", func(t *testing.T) {
		t.Parallel()

		for _, when := range []string{"before", "during"} {
			t.Run(when, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if when == "before" {
					cancel()
				}
				called := false
				interceptor := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
					return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
						called = true
						cancel()
						return next(ctx, req)
					}
				})
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, statusv3alphaconnect.StatusServiceGetStatusProcedure, strings.NewReader("{}"))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				NewAPI(Options{}).Handler(connect.WithInterceptors(interceptor)).ServeHTTP(recorder, request)
				var response struct {
					Code string `json:"code"`
				}
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				require.Equal(t, "canceled", response.Code)
				require.Equal(t, when == "during", called)
			})
		}
	})

	t.Run("defaults unary and stream concurrency independently", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{UnaryConcurrency: 1})
		require.Equal(t, 1, cap(api.admission.unary))
		require.GreaterOrEqual(t, cap(api.admission.streams), 8)

		api = NewAPI(Options{StreamConcurrency: 1})
		require.GreaterOrEqual(t, cap(api.admission.unary), 8)
		require.Equal(t, 1, cap(api.admission.streams))
	})

	t.Run("does not count parent deadlines as configured unary timeouts", func(t *testing.T) {
		t.Parallel()

		for _, timeout := range []time.Duration{0, time.Hour} {
			t.Run(timeout.String(), func(t *testing.T) {
				t.Parallel()

				api := NewAPI(Options{UnaryTimeout: timeout})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer cancel()
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, statusv3alphaconnect.StatusServiceGetStatusProcedure, nil)
				handler := api.controlHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					<-r.Context().Done()
				}), connect.NewErrorWriter())
				handler.ServeHTTP(httptest.NewRecorder(), request)

				labels := prometheus.Labels{"service": statusv3alphaconnect.StatusServiceName, "procedure": "GetStatus"}
				require.Zero(t, testutil.ToFloat64(api.admission.metrics.unaryDeadlines.With(labels)))
			})
		}
	})

	t.Run("limits unary RPCs independently", func(t *testing.T) {
		t.Parallel()

		admission := &admissionInterceptor{
			unary:   make(chan struct{}, 1),
			streams: make(chan struct{}, 1),
			metrics: newRPCMetrics(nil),
		}
		unary := procedureDescriptor{service: "test", procedure: "Unary", streamType: connect.StreamTypeUnary}
		stream := procedureDescriptor{service: "test", procedure: "Stream", streamType: connect.StreamTypeServer}

		releaseUnary, err := admission.enter(unary)
		require.NoError(t, err)
		_, err = admission.enter(unary)
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))

		releaseStream, err := admission.enter(stream)
		require.NoError(t, err)
		releaseStream()
		releaseUnary()

		releaseUnary, err = admission.enter(unary)
		require.NoError(t, err)
		releaseUnary()
	})

	t.Run("limits and releases streams over HTTP", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{UnaryConcurrency: 1, StreamConcurrency: 1})
		api.Update(&config.Config{})
		srv := newTestServer(t, api.Handler(), false)
		healthClient := grpchealth.NewClient(srv.Client(), srv.URL)
		labels := prometheus.Labels{"service": grpchealth.HealthV1ServiceName, "procedure": "Watch"}
		streamsInFlight := func() float64 {
			return testutil.ToFloat64(api.admission.metrics.streamInFlight.With(labels))
		}

		firstCtx, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()
		first := healthClient.Watch(firstCtx, &grpchealth.CheckRequest{})
		event := requireRecv(t, first, waitTimeout)
		require.NoError(t, event.Err)
		require.Eventually(t, func() bool { return streamsInFlight() == 1 }, waitTimeout, pollInterval)

		statusClient := statusv3alphaconnect.NewStatusServiceClient(srv.Client(), srv.URL)
		_, err := statusClient.GetStatus(t.Context(), connect.NewRequest(&statusv3alpha.GetStatusRequest{}))
		require.NoError(t, err)

		second := healthClient.Watch(t.Context(), &grpchealth.CheckRequest{})
		event = requireRecv(t, second, waitTimeout)
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(event.Err))
		require.Equal(t, 1.0, testutil.ToFloat64(api.admission.metrics.streamLimitExceeded.With(labels)))

		cancelFirst()
		requireClosed(t, first, waitTimeout)
		require.Eventually(t, func() bool { return streamsInFlight() == 0 }, waitTimeout, pollInterval)

		thirdCtx, cancelThird := context.WithCancel(t.Context())
		defer cancelThird()
		third := healthClient.Watch(thirdCtx, &grpchealth.CheckRequest{})
		event = requireRecv(t, third, waitTimeout)
		require.NoError(t, event.Err)
		cancelThird()
		requireClosed(t, third, waitTimeout)
	})

	t.Run("releases stream capacity after cancellation", func(t *testing.T) {
		t.Parallel()

		api := NewAPI(Options{StreamConcurrency: 1})
		wrapped := api.admission.WrapStreamingHandler(func(ctx context.Context, _ connect.StreamingHandlerConn) error {
			<-ctx.Done()
			return context.Cause(ctx)
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, wrapped(ctx, fakeStreamingConn{}), context.Canceled)
	})

	t.Run("panics on missing internal request state", func(t *testing.T) {
		t.Parallel()

		admission := &admissionInterceptor{procedures: map[string]procedureDescriptor{}}
		require.PanicsWithValue(t, "missing Connect procedure descriptor for /missing", func() { admission.descriptor("/missing") })
		require.PanicsWithValue(t, "missing Connect unary request state", func() { unaryRequestStateFromContext(t.Context()) })
	})
}
