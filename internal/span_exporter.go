package internal

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	root "github.com/apitally/apitally-go"
)

// exportSpan is Apitally's copy of a span. Embedding the original satisfies
// ReadOnlySpan's unexported method. The copy owns the storage it overrides and
// never modifies the original's slices, which the application's processors
// share.
type exportSpan struct {
	sdktrace.ReadOnlySpan
	attributes []attribute.KeyValue
	resource   *resource.Resource
	kind       trace.SpanKind
	endTime    time.Time
	payload    *payloadStash
}

// payloadStash holds a request's captured headers and raw bodies until the
// span exporter redacts them on its own goroutine.
type payloadStash struct {
	requestHeader    http.Header
	responseHeader   http.Header
	requestBody      []byte
	responseBody     []byte
	requestEncoding  string
	responseEncoding string
}

func newExportSpan(span sdktrace.ReadOnlySpan, attrs []attribute.KeyValue) *exportSpan {
	return &exportSpan{ReadOnlySpan: span, attributes: attrs, resource: span.Resource(), kind: span.SpanKind(), endTime: span.EndTime()}
}

func (s *exportSpan) Attributes() []attribute.KeyValue { return s.attributes }
func (s *exportSpan) Resource() *resource.Resource     { return s.resource }
func (s *exportSpan) SpanKind() trace.SpanKind         { return s.kind }
func (s *exportSpan) EndTime() time.Time               { return s.endTime }

// newRequestExportSpan copies an ended request member for export. A reused
// SERVER span's copy carries Apitally's attributes and ends no earlier than
// transport observation. Other SERVER spans in the request come from stacked
// HTTP instrumentation and are exported as INTERNAL.
func (r *sdkRuntime) newRequestExportSpan(s *RequestState, span sdktrace.ReadOnlySpan) *exportSpan {
	c := newExportSpan(span, span.Attributes())
	c.resource = r.exportResource(span.Resource())
	if span.SpanContext().SpanID() != s.span.SpanContext().SpanID() {
		if c.kind == trace.SpanKindServer {
			c.kind = trace.SpanKindInternal
			scope := span.InstrumentationScope().Name
			warnOnce("duplicate-server-span-"+scope, "Instrumentation scope "+scope+" starts SERVER spans inside Apitally's request span. Apitally exports them as INTERNAL spans, but other exporters receive two SERVER spans per request. Install that instrumentation outside Apitally's middleware.")
		}
		return c
	}
	if !s.isSpanCreated {
		c.attributes = mergeAttributes(span.Attributes(), s.requestAttributes, s.transportAttributes)
		if s.transportEnd.After(c.endTime) {
			c.endTime = s.transportEnd
		}
	}
	// Read at release, so keys set on a reused span after transport
	// observation are listed.
	s.mu.Lock()
	keys := s.customAttributeKeys
	s.mu.Unlock()
	if len(keys) > 0 {
		// The span snapshot's attributes can share the application span's backing array.
		c.attributes = append(slices.Clip(c.attributes), attribute.StringSlice("apitally.request.custom_attribute_keys", keys))
	}
	c.payload = s.payload
	return c
}

// exportResource returns res with Apitally's process identity and
// environment, which spans of an application's provider lack.
func (r *sdkRuntime) exportResource(res *resource.Resource) *resource.Resource {
	if res == r.resource {
		return res
	}
	r.exportResourcesMu.Lock()
	defer r.exportResourcesMu.Unlock()
	if merged, ok := r.exportResources[res]; ok {
		return merged
	}
	merged, _ := resource.Merge(res, resource.NewSchemaless(
		attribute.String("service.instance.id", instanceID),
		attribute.String("deployment.environment.name", r.settings.config.Env),
	))
	r.exportResources[res] = merged
	return merged
}

// spanExporter redacts export copies on the span batch processor's goroutine
// and encodes them with the otlptrace exporter, whose client appends to the
// traces spool.
type spanExporter struct {
	redaction *redaction
	config    *root.Config
	otlp      *otlptrace.Exporter
}

func newSpanExporter(red *redaction, s *settings, sp *spool) *spanExporter {
	return &spanExporter{redaction: red, config: &s.config, otlp: otlptrace.NewUnstarted(spoolTraceClient{spool: sp})}
}

func (e *spanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	defer recoverAndLogPanic("span export")
	processed := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		if e.process(span) {
			processed = append(processed, span)
		}
	}
	for chunk := range slices.Chunk(processed, recordsPerEncodedChunk) {
		_ = e.otlp.ExportSpans(ctx, chunk)
	}
	return nil
}

func (e *spanExporter) Shutdown(context.Context) error { return nil }

// process redacts an export copy. It returns false when redaction fails, so
// the span never leaves the process unredacted.
func (e *spanExporter) process(span sdktrace.ReadOnlySpan) (ok bool) {
	defer recoverAndLogPanic("span redaction")
	// Request release passes only export copies to the batch processor.
	c := span.(*exportSpan)
	c.attributes = e.redaction.redactSpanAttributes(c.attributes)
	if p := c.payload; p != nil {
		c.payload = nil
		// Body mask callbacks receive the copy with its headers and without its bodies.
		c.attributes = slices.Concat(c.attributes,
			e.redaction.headerAttributes(requestHeaderPrefix, p.requestHeader),
			e.redaction.headerAttributes(responseHeaderPrefix, p.responseHeader))
		var bodies []attribute.KeyValue
		if value, ok := e.redaction.processBody(c, p.requestBody, p.requestEncoding, "MaskRequestBody", e.config.MaskRequestBody); ok {
			bodies = append(bodies, attribute.KeyValue{Key: "apitally.request.body", Value: value})
		}
		if value, ok := e.redaction.processBody(c, p.responseBody, p.responseEncoding, "MaskResponseBody", e.config.MaskResponseBody); ok {
			bodies = append(bodies, attribute.KeyValue{Key: "apitally.response.body", Value: value})
		}
		c.attributes = append(c.attributes, bodies...)
	}
	// Official otlptrace encodes invalid UTF-8 string values as bytes, which
	// would change the type of attributes like url.path. Replace invalid
	// sequences here so exported strings stay strings.
	c.attributes = replaceInvalidUTF8InAttributes(c.attributes)
	return true
}

func replaceInvalidUTF8InAttributes(attrs []attribute.KeyValue) []attribute.KeyValue {
	out := attrs
	for i, kv := range attrs {
		switch kv.Value.Type() {
		case attribute.STRING:
			s := kv.Value.AsString()
			if utf8.ValidString(s) {
				continue
			}
			if &out[0] == &attrs[0] {
				out = slices.Clone(attrs)
			}
			out[i].Value = attribute.StringValue(strings.ToValidUTF8(s, "\uFFFD"))
		case attribute.STRINGSLICE:
			values := kv.Value.AsStringSlice()
			var replaced []string
			for j, s := range values {
				if utf8.ValidString(s) {
					continue
				}
				if replaced == nil {
					replaced = slices.Clone(values)
				}
				replaced[j] = strings.ToValidUTF8(s, "\uFFFD")
			}
			if replaced == nil {
				continue
			}
			if &out[0] == &attrs[0] {
				out = slices.Clone(attrs)
			}
			out[i].Value = attribute.StringSliceValue(replaced)
		}
	}
	return out
}

type spoolTraceClient struct {
	spool *spool
}

func (c spoolTraceClient) Start(context.Context) error { return nil }
func (c spoolTraceClient) Stop(context.Context) error  { return nil }

func (c spoolTraceClient) UploadTraces(_ context.Context, spans []*tracepb.ResourceSpans) error {
	c.spool.appendMessage(signalTraces, &tracepb.TracesData{ResourceSpans: spans})
	return nil
}
