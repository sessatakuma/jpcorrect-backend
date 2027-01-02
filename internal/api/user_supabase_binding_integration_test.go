package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/testutil"
)

// newUserBindingTestEnv wires the real user handlers to a real PostgreSQL
// schema, so the regression tests observe both the HTTP response and the
// persisted User row. The handlers are mounted directly: the user identity
// middleware is #73's contract and is out of scope here.
func newUserBindingTestEnv(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	api := NewAPI("", "", "", http.DefaultTransport.(*http.Transport).Clone(), db, "", nil)
	t.Cleanup(api.Close)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/v1/users", api.UserCreateHandler)
	router.PUT("/v1/users/:id", api.UserUpdateHandler)

	return router, db
}

func serveUserRequest(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func reloadUser(t *testing.T, db *gorm.DB, id uuid.UUID) domain.User {
	t.Helper()

	var user domain.User
	require.NoError(t, db.WithContext(context.Background()).First(&user, "id = ?", id).Error)
	return user
}

// TestUserCreateBindsSupabaseUserID pins the admin raw create contract (spec
// §3.15): the route binds a whole domain.User, including the Supabase identity
// mapping. The system-admin gate that keeps plain callers away from this route
// is covered at the router level in admin_gate_test.go and
// user_takeover_integration_test.go.
func TestUserCreateBindsSupabaseUserID(t *testing.T) {
	router, db := newUserBindingTestEnv(t)
	ctx := context.Background()

	sub := uuid.New()
	email := "bind-post@example.com"
	body := fmt.Sprintf(
		`{"email":"%s","name":"Bind Post","role":"staff","points":5,"supabase_user_id":"%s"}`,
		email, sub.String())

	rec := serveUserRequest(t, router, http.MethodPost, "/v1/users", body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var created domain.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotEqual(t, uuid.Nil, created.ID)

	stored := reloadUser(t, db, created.ID)
	require.NotNil(t, stored.SupabaseUserID)
	assert.Equal(t, sub, *stored.SupabaseUserID, "the raw create must persist the identity binding")
	assert.Equal(t, domain.UserRoleStaff, stored.Role)
	assert.Equal(t, 5, stored.Points)

	var count int64
	require.NoError(t, db.WithContext(ctx).Model(&domain.User{}).
		Where("email = ?", email).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestUserUpdateRebindsSupabaseUserID pins that PUT /v1/users/:id replaces the
// identity mapping when the admin supplies supabase_user_id.
func TestUserUpdateRebindsSupabaseUserID(t *testing.T) {
	router, db := newUserBindingTestEnv(t)
	ctx := context.Background()

	original := uuid.New()
	replacement := uuid.New()
	bound := domain.User{
		ID:             uuid.New(),
		Email:          "bind-put@example.com",
		Name:           "Originally Bound",
		SupabaseUserID: &original,
	}
	require.NoError(t, db.WithContext(ctx).Create(&bound).Error)

	body := fmt.Sprintf(
		`{"email":"%s","name":"Rebound","supabase_user_id":"%s"}`,
		bound.Email, replacement.String())

	rec := serveUserRequest(t, router, http.MethodPut, "/v1/users/"+bound.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	require.NotNil(t, updated.SupabaseUserID)
	assert.Equal(t, replacement, *updated.SupabaseUserID)
	assert.Equal(t, "Rebound", updated.Name)

	stored := reloadUser(t, db, bound.ID)
	require.NotNil(t, stored.SupabaseUserID)
	assert.Equal(t, replacement, *stored.SupabaseUserID, "the raw update must replace the existing binding")
	assert.Equal(t, "Rebound", stored.Name)
}

// TestUserUpdatePreservesSupabaseUserIDWhenOmitted pins the full-row Save
// protection: omitting supabase_user_id from PUT updates the other fields and
// keeps the existing Supabase binding instead of clearing it.
func TestUserUpdatePreservesSupabaseUserIDWhenOmitted(t *testing.T) {
	router, db := newUserBindingTestEnv(t)
	ctx := context.Background()

	original := uuid.New()
	bound := domain.User{
		ID:             uuid.New(),
		Email:          "bind-keep@example.com",
		Name:           "Before Update",
		SupabaseUserID: &original,
	}
	require.NoError(t, db.WithContext(ctx).Create(&bound).Error)

	body := fmt.Sprintf(
		`{"email":"%s","name":"After Update","timezone":"Asia/Tokyo"}`,
		bound.Email)

	rec := serveUserRequest(t, router, http.MethodPut, "/v1/users/"+bound.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	require.NotNil(t, updated.SupabaseUserID)
	assert.Equal(t, original, *updated.SupabaseUserID)
	assert.Equal(t, "After Update", updated.Name)

	stored := reloadUser(t, db, bound.ID)
	require.NotNil(t, stored.SupabaseUserID)
	assert.Equal(t, original, *stored.SupabaseUserID, "omitting supabase_user_id must keep the existing binding")
	assert.Equal(t, "After Update", stored.Name)
	assert.Equal(t, "Asia/Tokyo", stored.Timezone)
}
