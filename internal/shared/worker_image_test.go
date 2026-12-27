package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWorkerImage(t *testing.T) {
	const linked = "example.com/worker:1.2.3"
	tests := map[string]struct{ env, linked, want string }{
		"env overrides the linked image":  {"mirror/worker:9", linked, "mirror/worker:9"},
		"linked image without env":        {"", linked, linked},
		"fallback without env or link":    {"", "", fallbackWorkerImage},
		"fallback for a link without tag": {"", "example.com/worker:", fallbackWorkerImage},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, workerImage(tc.env, tc.linked))
		})
	}
}
