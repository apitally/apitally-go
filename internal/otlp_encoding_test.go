package internal

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/apitally/apitally-go/internal/testutils"
)

func TestInvalidUTF8IsReplacedInExportedTelemetry(t *testing.T) {
	server := testutils.NewOTLPServer(t)
	registerForTest(t, server, nil)
	appURL := startTestApp(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		CaptureError(r.Context(), errors.New("bad \xff err"))
		writeOK(w, r)
	}))

	testutils.Get(t, appURL+"/items/%ff")
	require.NoError(t, Shutdown(context.Background()))

	span := server.SingleSpan(t)
	assert.Equal(t, "/items/\uFFFD", testutils.Attributes(span.Attributes)["url.path"])
	require.Len(t, span.Events, 1)
	assert.Equal(t, "bad \uFFFD err", testutils.Attributes(span.Events[0].Attributes)["exception.message"])
}
