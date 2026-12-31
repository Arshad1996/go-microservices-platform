package httpx

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Check is a named dependency probe used by the readiness endpoint.
type Check struct {
	Name string
	Fn   func(ctx context.Context) error
}

// Healthz reports that the process is alive. It never touches dependencies.
func Healthz() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// Readyz runs every dependency check with a bounded deadline. It returns 200
// only when all checks pass; otherwise 503 with the failing dependency names.
// Error details are not exposed.
func Readyz(checks []Check, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()

		type result struct {
			name string
			err  error
		}
		results := make(chan result, len(checks))
		var wg sync.WaitGroup
		for _, chk := range checks {
			wg.Add(1)
			go func(chk Check) {
				defer wg.Done()
				results <- result{name: chk.Name, err: chk.Fn(ctx)}
			}(chk)
		}
		go func() { wg.Wait(); close(results) }()

		status := make(map[string]string, len(checks))
		ready := true
		for i := 0; i < len(checks); i++ {
			r := <-results
			if r.err != nil {
				status[r.name] = "unavailable"
				ready = false
			} else {
				status[r.name] = "ok"
			}
		}

		if !ready {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "checks": status})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready", "checks": status})
	}
}
