package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cto-up/core-lib/pkg/shared/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// office#787: a member could stop their organisation's scheduled jobs.
func TestOnlyAnAdminChangesJobs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &CronHandler{
		JobAuditLogHandler:   newJobAuditLogHandler(nil, nil),
		RegisteredJobHandler: newRegisteredJobHandler(nil, nil),
	}
	id := uuid.New()
	writes := map[string]func(c *gin.Context){
		"DeleteJob":           func(c *gin.Context) { h.DeleteJob(c, id) },
		"DeleteJobAuditLog":   func(c *gin.Context) { h.DeleteJobAuditLog(c, id) },
		"UpdateRegisteredJob": func(c *gin.Context) { h.UpdateRegisteredJob(c, id) },
	}
	// No tenant is set, so a caller who is let in stops at the 500 that says so.
	want := map[string]int{
		"USER":           http.StatusForbidden,
		"ADMIN":          http.StatusInternalServerError,
		"CUSTOMER_ADMIN": http.StatusInternalServerError,
		"SUPER_ADMIN":    http.StatusInternalServerError,
	}
	for name, call := range writes {
		for role, code := range want {
			t.Run(name+"/"+role, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				c.Set(auth.AUTH_CLAIMS, map[string]interface{}{role: true})
				call(c)
				if w.Code != code {
					t.Fatalf("status = %d, want %d", w.Code, code)
				}
			})
		}
	}
}
