package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/model"
)

// BodyLimit caps request bodies at def bytes, or at perRoute[c.FullPath()] for
// the routes listed there. Being the default rather than something each route
// opts into, it also covers routes added later and paths that match none.
//
// A body that declares its size is refused with 413 before any of it is read.
// One that doesn't (chunked) fails to read past the limit, which handlers
// report as they do any malformed body.
func BodyLimit(def int64, perRoute map[string]int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit, ok := perRoute[c.FullPath()]
		if !ok {
			limit = def
		}
		if c.Request.ContentLength > limit {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, model.ErrorResponse{
				Error:   "request_too_large",
				Message: "request body is too large",
			})
			return
		}
		if c.Request.Body != nil && c.Request.Body != http.NoBody {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}
