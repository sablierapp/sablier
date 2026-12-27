package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gotest.tools/v3/assert"
)

func TestStructuredLogger_IgnoresFailingHealth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs bytes.Buffer
	r := gin.New()
	r.Use(StructuredLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	status := http.StatusServiceUnavailable
	handler := func(c *gin.Context) { c.Status(status) }
	r.GET("/base/api/instances/health", handler)
	r.GET("/other", handler)

	request := func(path string) {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	request("/base/api/instances/health?names=web")
	assert.Equal(t, logs.String(), "")

	request("/other")
	assert.Assert(t, strings.Contains(logs.String(), "level=ERROR"))

	logs.Reset()
	status = http.StatusInternalServerError
	request("/base/api/instances/health?names=web")
	assert.Assert(t, strings.Contains(logs.String(), "level=ERROR"), "a real server error is still logged")
}
