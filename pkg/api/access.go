package api

import (
	"net/http"

	"github.com/cto-up/core-lib/pkg/shared/auth"
	"github.com/gin-gonic/gin"
)

// requireAdmin refuses a write from a plain member. The auth middleware gates
// only /api/v1/users, /admin-api and /superadmin-api by role, and these routes
// live under /api/v1/cron.
func requireAdmin(c *gin.Context) bool {
	if auth.IsAdmin(c) || auth.IsCustomerAdmin(c) || auth.IsSuperAdmin(c) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "Admin privileges required"})
	return false
}
