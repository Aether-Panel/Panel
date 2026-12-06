package services

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/SkyPanel/SkyPanel/v3/internal/models"
	"github.com/stretchr/testify/assert"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupSessionTestDB(t *testing.T) *gorm.DB {
	dbPath := filepath.Join(t.TempDir(), "session_test.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	err = db.AutoMigrate(&models.User{}, &models.Role{}, &models.Permissions{}, &models.Client{}, &models.Server{}, &models.Session{}, &models.Node{}, &models.UserSetting{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	return db
}

func createTestUser(t *testing.T, db *gorm.DB) *models.User {
	user := &models.User{
		Username:       "session-test-user",
		Email:          "session-test@example.com",
		HashedPassword: "dummy_hashed_password",
	}
	if !assert.NoError(t, db.Create(user).Error) {
		t.FailNow()
	}
	return user
}

func TestHashToken(t *testing.T) {
	token := "some-session-token-value"

	first, err := HashToken(token)
	assert.NoError(t, err)
	second, err := HashToken(token)
	assert.NoError(t, err)

	// Deterministic: same input always yields the same hash
	assert.Equal(t, first, second)

	// A different token must produce a different hash
	other, err := HashToken("different-token")
	assert.NoError(t, err)
	assert.NotEqual(t, first, other)

	// Length of a sha256 hex digest is 64 characters
	assert.Len(t, first, 64)
}

func TestSession_CreateAndValidateForUser(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	ss := &Session{DB: db}

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	assert.NotEmpty(t, token)

	// Validate must succeed with the plaintext token
	session, err := ss.Validate(token)
	assert.NoError(t, err)
	assert.NotNil(t, session)
	if user.ID != 0 {
		assert.Equal(t, user.ID, *session.UserID)
	}
	assert.WithinDuration(t, time.Now().Add(SessionLength), session.ExpirationTime, time.Minute)
}

func TestSession_CreateAndValidateForClient(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	client := &models.Client{
		ClientID:           "test-client-id",
		HashedClientSecret: "dummy_hashed_secret",
		UserID:             user.ID,
		Name:               "test-client",
	}
	if !assert.NoError(t, db.Create(client).Error) {
		t.FailNow()
	}

	ss := &Session{DB: db}

	token, err := ss.CreateForClient(client)
	assert.NoError(t, err)
	assert.NotEmpty(t, token)

	session, err := ss.Validate(token)
	assert.NoError(t, err)
	assert.NotNil(t, session)
	if client.ID != 0 {
		assert.Equal(t, client.ID, *session.ClientID)
	}
}

func TestSession_ValidateExpiredReturnsError(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	ss := &Session{DB: db}

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)

	// Force the session to already be expired
	db.Model(&models.Session{}).Where("token = ?", func() string {
		h, _ := HashToken(token)
		return h
	}()).Update("expiration_time", time.Now().Add(-time.Hour))

	_, err = ss.Validate(token)
	assert.Error(t, err)
}

func TestSession_SlidingExpirationRenewsWhenHalfElapsed(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	ss := &Session{DB: db}

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	hashed, err := HashToken(token)
	assert.NoError(t, err)

	// Simulate that more than half the session lifetime has elapsed: expiration
	// is < SessionLength away from now (but still in the future so Validate
	// matches). Sliding expiration must renew the clock forward by SessionLength.
	past := time.Now().Add(10 * time.Minute)
	err = db.Model(&models.Session{}).Where("token = ?", hashed).Update("expiration_time", past).Error
	assert.NoError(t, err)

	session, err := ss.Validate(token)
	assert.NoError(t, err)
	assert.NotNil(t, session)
	assert.True(t, session.ExpirationTime.After(time.Now().Add(SessionLength/2)))
}

func TestSession_ValidateDoesNotRenewEarly(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	ss := &Session{DB: db}

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)

	// Fresh session: less than half lifetime elapsed, so expiration is NOT rewritten.
	fresh, err := ss.Validate(token)
	assert.NoError(t, err)

	var stored models.Session
	err = db.First(&stored, "token = ?", func() string {
		h, _ := HashToken(token)
		return h
	}()).Error
	assert.NoError(t, err)

	assert.Equal(t, stored.ExpirationTime, fresh.ExpirationTime)
}

func TestSession_ExpireRemovesSession(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)

	ss := &Session{DB: db}

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)

	err = ss.Expire(token)
	assert.NoError(t, err)

	_, err = ss.Validate(token)
	assert.Error(t, err)
}

func TestSession_ValidateNode(t *testing.T) {
	db := setupSessionTestDB(t)
	ss := &Session{DB: db}

	// LocalNode path: secret matches the in-memory local node
	local, err := ss.ValidateNode(models.LocalNode.Secret)
	assert.NoError(t, err)
	assert.NotNil(t, local)

	// A random secret should not match unless present in the DB
	_, err = ss.ValidateNode("definitely-not-a-valid-secret")
	assert.Error(t, err)
}

func TestSession_ExpireAllForUserKeepsOnlyTheCurrentSession(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)
	ss := &Session{DB: db}

	current, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	other, err := ss.CreateForUser(user)
	assert.NoError(t, err)

	assert.NoError(t, ss.ExpireAllForUser(user.ID, current))

	_, err = ss.Validate(current)
	assert.NoError(t, err, "the session that changed the password stays open")
	_, err = ss.Validate(other)
	assert.Error(t, err, "other sessions are closed")

	assert.NoError(t, ss.ExpireAllForUser(user.ID, ""))
	_, err = ss.Validate(current)
	assert.Error(t, err)
}

func TestSession_PruneExpiredKeepsLiveSessions(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)
	ss := &Session{DB: db}

	live, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	expired, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	expiredHash, err := HashToken(expired)
	assert.NoError(t, err)
	assert.NoError(t, db.Model(&models.Session{}).Where("token = ?", expiredHash).Update("expiration_time", time.Now().Add(-time.Minute)).Error)

	assert.NoError(t, ss.PruneExpired(time.Now()))

	var count int64
	db.Model(&models.Session{}).Where("token = ?", expiredHash).Count(&count)
	assert.Zero(t, count, "the expired row is deleted")
	_, err = ss.Validate(live)
	assert.NoError(t, err, "the live session stays")
}

// Creating a session also clears out the expired ones, at most once per sessionPruneEvery
func TestSession_CreatePrunesExpiredSessions(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)
	ss := &Session{DB: db}

	old, err := ss.CreateForUser(user)
	assert.NoError(t, err)
	oldHash, err := HashToken(old)
	assert.NoError(t, err)
	assert.NoError(t, db.Model(&models.Session{}).Where("token = ?", oldHash).Update("expiration_time", time.Now().Add(-time.Minute)).Error)

	previous := lastSessionPrune.Load()
	lastSessionPrune.Store(time.Now().Add(-2 * sessionPruneEvery).Unix())
	t.Cleanup(func() { lastSessionPrune.Store(previous) })

	_, err = ss.CreateForUser(user)
	assert.NoError(t, err)

	var count int64
	db.Model(&models.Session{}).Where("token = ?", oldHash).Count(&count)
	assert.Zero(t, count)
}

func TestParseSessionExpiration(t *testing.T) {
	cases := []struct {
		input     string
		wantDur   time.Duration
		wantCanon string
		wantErr   bool
	}{
		{"", SessionLength, "", false},
		{"never", PersistentSessionLength, "never", false},
		{"NEVER", PersistentSessionLength, "never", false},
		{"0", PersistentSessionLength, "never", false},
		{"24", 24 * time.Hour, "24h", false},
		{"168h", 168 * time.Hour, "168h", false},
		{"8760h", 8760 * time.Hour, "8760h", false},
		{"-1", 0, "", true},
		{"0h", 0, "", true},
		{"8761h", 0, "", true},
		{"abc", 0, "", true},
	}

	for _, tc := range cases {
		dur, canon, err := ParseSessionExpiration(tc.input)
		if tc.wantErr {
			assert.Error(t, err, "input %q should fail", tc.input)
		} else {
			assert.NoError(t, err, "input %q should succeed", tc.input)
			assert.Equal(t, tc.wantDur, dur)
			assert.Equal(t, tc.wantCanon, canon)
		}
	}
}

func TestSession_UserConfiguredExpiration(t *testing.T) {
	db := setupSessionTestDB(t)
	user := createTestUser(t, db)
	ss := &Session{DB: db}

	// Default is SessionLength
	assert.Equal(t, SessionLength, ss.UserSessionLength(user.ID))

	// Configure "never" -> PersistentSessionLength
	assert.NoError(t, db.Create(&models.UserSetting{
		UserID: user.ID,
		Key:    UserSessionExpirationKey,
		Value:  "never",
	}).Error)

	assert.Equal(t, PersistentSessionLength, ss.UserSessionLength(user.ID))

	token, err := ss.CreateForUser(user)
	assert.NoError(t, err)

	session, err := ss.Validate(token)
	assert.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(PersistentSessionLength), session.ExpirationTime, time.Minute)

	// RefreshTokenExpiration updates an existing session to a new duration
	assert.NoError(t, ss.RefreshTokenExpiration(token, 48*time.Hour))
	hashed, _ := HashToken(token)
	var updated models.Session
	assert.NoError(t, db.Where("token = ?", hashed).First(&updated).Error)
	assert.WithinDuration(t, time.Now().Add(48*time.Hour), updated.ExpirationTime, time.Minute)

	// Client sessions must ignore user's persistent preference and use SessionLength
	client := &models.Client{
		ClientID:           "client-fixed-ttl",
		HashedClientSecret: "dummy",
		UserID:             user.ID,
		Name:               "client",
	}
	assert.NoError(t, db.Create(client).Error)
	clientToken, err := ss.CreateForClient(client)
	assert.NoError(t, err)
	clientSess, err := ss.Validate(clientToken)
	assert.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(SessionLength), clientSess.ExpirationTime, time.Minute)
}
