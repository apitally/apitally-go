package internal

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/apitally/apitally-go/internal/testutils"
)

func TestInvalidUTF8IsReplacedInExportedTelemetry(t *testing.T) {
	server := testutils.NewOTLPServer(t)
	registerForTest(t, server, nil)
	appURL := startTestApp(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		CaptureError(r.Context(), errors.New("bad \xff err"))
		slog.InfoContext(r.Context(), "bad \xff log")
		SetRequestAttributes(r.Context(),
			attribute.KeyValue{Key: "meta", Value: attribute.MapValue(attribute.String("note", "x\xff"))},
			attribute.KeyValue{Key: "tags", Value: attribute.SliceValue(attribute.StringValue("y\xff"))},
		)
		writeOK(w, r)
	}))

	testutils.Get(t, appURL+"/items/%ff")
	require.NoError(t, Shutdown(context.Background()))

	span := server.SingleSpan(t)
	attrs := testutils.Attributes(span.Attributes)
	assert.Equal(t, "/items/\uFFFD", attrs["url.path"])
	assert.Equal(t, map[string]any{"note": "x\uFFFD"}, attrs["meta"])
	assert.Equal(t, []any{"y\uFFFD"}, attrs["tags"])
	require.Len(t, span.Events, 1)
	assert.Equal(t, "bad \uFFFD err", testutils.Attributes(span.Events[0].Attributes)["exception.message"])
	logRecords := server.ApplicationLogRecords(t)
	require.Len(t, logRecords, 1)
	assert.Equal(t, "bad \uFFFD log", logRecords[0].Body.GetStringValue())
}
