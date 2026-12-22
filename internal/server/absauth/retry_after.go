// file: internal/server/absauth/retry_after.go
// guid: f4881432-1772-4d8d-a653-33fde6815d7a

package absauth

import "github.com/gin-gonic/gin"

// RetryAfterSeconds is the Retry-After value (seconds) every ABS login and
// refresh 429 carries: the failure windows the budgets refill over are measured
// in minutes, so a shorter hint would only invite a client to hammer a refusal.
const RetryAfterSeconds = "60"

// SetRetryAfter adds the Retry-After header every handler-level 429 sends.
func SetRetryAfter(c *gin.Context) { c.Header("Retry-After", RetryAfterSeconds) }
