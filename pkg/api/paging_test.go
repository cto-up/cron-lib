package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cto-up/core-lib/pkg/shared/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	api "github.com/cto-up/cron-lib/api/openapi"
	"github.com/cto-up/cron-lib/pkg/db"
	"github.com/cto-up/cron-lib/pkg/db/repository"
)

// argsDB answers every query with nothing and keeps what the list asked for.
type argsDB struct{ limit, offset int32 }

type noRows struct{ pgx.Rows }

func (noRows) Close()            {}
func (noRows) Err() error        { return nil }
func (noRows) Next() bool        { return false }
func (noRows) Scan(...any) error { return nil }
func (d *argsDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (d *argsDB) QueryRow(context.Context, string, ...any) pgx.Row { return noRows{} }
func (d *argsDB) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	var page []int32
	for _, a := range args {
		if n, ok := a.(int32); ok {
			page = append(page, n)
		}
	}
	d.offset, d.limit = page[0], page[1]
	return noRows{}, nil
}

// office#830
func TestAJobsLogGivesAtMostFiftyRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for query, want := range map[string]argsDB{
		"":                                 {10, 0},
		"pageSize=50&page=2":               {50, 50},
		"pageSize=51":                      {50, 0},
		"pageSize=2000000000":              {50, 0},
		"pageSize=50&page=2000000000":      {50, 2147483550},
		"pageSize=2000000000&page=9999999": {50, 499999900},
	} {
		got := &argsDB{}
		h := newRegisteredJobHandler(&db.Store{Queries: repository.New(got)}, nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		c.Set(auth.AUTH_TENANT_ID_KEY, "t")
		h.GetJobAuditLogs(c, uuid.New(), api.GetJobAuditLogsParams{})
		if w.Code != http.StatusOK || *got != want {
			t.Errorf("%s = %d, %+v, want %+v", query, w.Code, *got, want)
		}
	}
}
