// ext_proc gRPC server for Envoy external processing.
// This service acts as a passthrough observer — it captures request/response
// headers and bodies for logging purposes without modifying any traffic.
// Designed to run as a sidecar alongside Envoy in an Istio service mesh.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	v3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	pb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
)

var (
	grpcport = flag.String("grpcport", ":18080", "grpcport")
)


// extProcServer implements the Envoy ExternalProcessor service.
// It observes all four phases (request headers, request body,
// response headers, response body) and emits a single consolidated
// log entry per request/response cycle.
type extProcServer struct {
	logger *logWorker
}

// healthCheckHandler satisfies the gRPC health checking protocol
// so that Kubernetes liveness/readiness probes work out of the box.
type healthCheckHandler struct{}

// headerPair holds a raw header key and value without any string formatting.
type headerPair struct {
	key   string
	value string
}

// logEntry holds raw request/response data. All string formatting happens
// in the background worker, keeping the Recv/Send loop allocation-free.
type logEntry struct {
	requestID   string
	reqHeaders  []headerPair
	requestBody []byte
	respHeaders []headerPair
	responseBody []byte
}

// logWorker manages async log output via a buffered channel and a background
// goroutine. Entries that arrive when the buffer is full are dropped to avoid
// blocking the Envoy response path.
type logWorker struct {
	ch      chan logEntry
	done    chan struct{}
	dropped atomic.Int64
}

// newLogWorker creates a logWorker with the given buffer capacity and starts
// the background drain goroutine.
func newLogWorker(bufSize int) *logWorker {
	w := &logWorker{
		ch:   make(chan logEntry, bufSize),
		done: make(chan struct{}),
	}
	go w.run()
	return w
}

// run drains log entries from the channel, formats them, and writes to stdout.
// All string building happens here — off the critical Envoy response path.
func (w *logWorker) run() {
	defer close(w.done)
	for entry := range w.ch {
		var msg strings.Builder
		msg.WriteString(fmt.Sprintf("\n========== REQUEST/RESPONSE [x-request-id: %s] ==========\n", entry.requestID))
		msg.WriteString("--- REQUEST HEADERS ---\n")
		for _, h := range entry.reqHeaders {
			msg.WriteString(fmt.Sprintf("  %s: %s\n", h.key, h.value))
		}
		msg.WriteString("--- REQUEST BODY ---\n")
		msg.Write(entry.requestBody)
		msg.WriteString("\n--- RESPONSE HEADERS ---\n")
		for _, h := range entry.respHeaders {
			msg.WriteString(fmt.Sprintf("  %s: %s\n", h.key, h.value))
		}
		msg.WriteString("--- RESPONSE BODY ---\n")
		msg.Write(entry.responseBody)
		msg.WriteString(fmt.Sprintf("\n========== END [x-request-id: %s] ==========", entry.requestID))
		log.Println(msg.String())
	}
	if d := w.dropped.Load(); d > 0 {
		log.Printf("WARNING: %d log entries were dropped due to full buffer", d)
	}
}

// enqueue sends a log entry to the background writer. If the buffer is full,
// the entry is dropped and the drop counter is incremented. This never blocks.
func (w *logWorker) enqueue(entry logEntry) {
	select {
	case w.ch <- entry:
	default:
		w.dropped.Add(1)
	}
}

// stop closes the log channel and blocks until all buffered entries have been
// written. Call this only after no more enqueue calls will be made.
func (w *logWorker) stop() {
	close(w.ch)
	<-w.done
}

func (s *healthCheckHandler) Check(ctx context.Context, in *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	log.Printf("health check from: %s", in.String())
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

func (s *healthCheckHandler) Watch(in *healthpb.HealthCheckRequest, srv healthpb.Health_WatchServer) error {
	return status.Error(codes.Unimplemented, "Watch is not implemented")
}

func (s *healthCheckHandler) List(context.Context, *healthpb.HealthListRequest) (*healthpb.HealthListResponse, error) {
	return &healthpb.HealthListResponse{}, nil
}

// Process handles a bidirectional stream from Envoy. Each stream corresponds
// to a single HTTP request flowing through the mesh. We use STREAMED body mode
// to avoid buffering large payloads while still capturing content for logging.
func (s *extProcServer) Process(srv pb.ExternalProcessor_ProcessServer) error {

	log.Println("Processing new ext_proc stream")
	ctx := srv.Context()

	// Accumulate raw data — no string formatting in the hot path
	var requestID string
	var reqHeaders []headerPair
	var requestBody []byte
	var respHeaders []headerPair
	var responseBody []byte

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		req, err := srv.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Unknown, "stream recv error: %v", err)
		}

		resp := &pb.ProcessingResponse{}
		switch v := req.Request.(type) {
		case *pb.ProcessingRequest_RequestHeaders:
			r := req.Request
			h := r.(*pb.ProcessingRequest_RequestHeaders)

			// Capture raw header pairs — formatting happens in the background worker
			for _, n := range h.RequestHeaders.Headers.Headers {
				reqHeaders = append(reqHeaders, headerPair{key: n.Key, value: string(n.RawValue)})
				if n.Key == "x-request-id" {
					requestID = string(n.RawValue)
				}
			}

			// Allow the request through and switch to streamed body mode
			// so we can capture the payload without buffering it entirely in memory
			resp = &pb.ProcessingResponse{
				Response: &pb.ProcessingResponse_RequestHeaders{
					RequestHeaders: &pb.HeadersResponse{},
				},
				ModeOverride: &v3.ProcessingMode{
					RequestBodyMode:    v3.ProcessingMode_STREAMED,
					ResponseHeaderMode: v3.ProcessingMode_SEND,
					ResponseBodyMode:   v3.ProcessingMode_STREAMED,
				},
			}

		case *pb.ProcessingRequest_RequestBody:
			r := req.Request
			b := r.(*pb.ProcessingRequest_RequestBody)

			// Capture request body chunk
			requestBody = append(requestBody, b.RequestBody.Body...)

			// Pass through unchanged
			resp = &pb.ProcessingResponse{
				Response: &pb.ProcessingResponse_RequestBody{
					RequestBody: &pb.BodyResponse{
						Response: &pb.CommonResponse{},
					},
				},
			}

		case *pb.ProcessingRequest_ResponseHeaders:
			r := req.Request
			h := r.(*pb.ProcessingRequest_ResponseHeaders)

			// Capture raw header pairs — formatting happens in the background worker
			for _, n := range h.ResponseHeaders.Headers.Headers {
				respHeaders = append(respHeaders, headerPair{key: n.Key, value: string(n.RawValue)})
			}

			// Continue without modification
			resp = &pb.ProcessingResponse{
				Response: &pb.ProcessingResponse_ResponseHeaders{
					ResponseHeaders: &pb.HeadersResponse{},
				},
			}

		case *pb.ProcessingRequest_ResponseBody:
			r := req.Request
			b := r.(*pb.ProcessingRequest_ResponseBody)

			// Capture response body chunk
			responseBody = append(responseBody, b.ResponseBody.Body...)

			// Pass through unchanged
			resp = &pb.ProcessingResponse{
				Response: &pb.ProcessingResponse_ResponseBody{
					ResponseBody: &pb.BodyResponse{
						Response: &pb.CommonResponse{},
					},
				},
			}

			// Once we receive EndOfStream, all chunks have arrived — hand off
			// raw data to the background worker for formatting and writing
			if b.ResponseBody.EndOfStream {
				s.logger.enqueue(logEntry{
					requestID:    requestID,
					reqHeaders:   reqHeaders,
					requestBody:  requestBody,
					respHeaders:  respHeaders,
					responseBody: responseBody,
				})

				// Reset for next request on this stream
				requestID = ""
				reqHeaders = nil
				requestBody = nil
				respHeaders = nil
				responseBody = nil
			}

		default:
			log.Printf("unhandled request phase: %v\n", v)
		}
		if err := srv.Send(resp); err != nil {
			log.Printf("failed to send response: %v", err)
		}
	}
}

func main() {

	flag.Parse()

	lis, err := net.Listen("tcp", *grpcport)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	// Start async log worker with a 4096-entry buffer (4x MaxConcurrentStreams)
	logger := newLogWorker(4096)

	serverOpts := []grpc.ServerOption{grpc.MaxConcurrentStreams(1000)}
	s := grpc.NewServer(serverOpts...)

	pb.RegisterExternalProcessorServer(s, &extProcServer{logger: logger})
	healthpb.RegisterHealthServer(s, &healthCheckHandler{})

	log.Printf("ext_proc server listening on %s\n", *grpcport)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-quit
		log.Println("shutting down...")
		s.GracefulStop()
	}()

	if err := s.Serve(lis); err != nil {
		log.Fatalf("gRPC server failed: %v", err)
	}

	// All streams have ended — drain any remaining buffered log entries
	logger.stop()
	log.Println("all log entries flushed, exiting")
}