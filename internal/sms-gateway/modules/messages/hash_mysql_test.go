package messages_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// The vector tests run in parallel against one database, so the schema is
// migrated exactly once: concurrent AutoMigrate runs race on CREATE TABLE.
var (
	mysqlMigrateOnce sync.Once
	errMySQLMigrate  error
)

// mysqlHashMu serializes HashProcessed runs: the multi-table UPDATE takes
// index locks that deadlock against a concurrent run on the same database.
var mysqlHashMu sync.Mutex

// sha256Hex is the MySQL SHA2(expr, 256) output format: lowercase hex.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// openMySQL opens the gated test database, migrates the schema it needs and
// returns the handle. Gated on MESSAGES_TEST_MYSQL_DSN: the HashProcessed
// statement is MySQL-only (multi-table UPDATE, SHA2, JSON_VALUE), so the
// exact hash vectors cannot run on sqlite. The database must be
// disposable - the tests migrate its schema and delete only the rows they
// seed.
func openMySQL(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := os.Getenv("MESSAGES_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("MESSAGES_TEST_MYSQL_DSN not set; skipping MySQL hash vector test")
	}

	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	mysqlMigrateOnce.Do(func() {
		errMySQLMigrate = errors.Join(devices.Migrate(db), messages.Migrate(db))
	})
	require.NoError(t, errMySQLMigrate)
	return db
}

// purgeUser removes every row a MySQL vector test seeded for one user.
func purgeUser(t *testing.T, db *gorm.DB, userID, deviceID string) {
	t.Helper()

	require.NoError(t, db.Exec(
		"DELETE FROM message_recipients WHERE message_id IN (SELECT id FROM messages WHERE user_id = ?)",
		userID,
	).Error)
	require.NoError(t, db.Exec(
		"DELETE FROM message_states WHERE message_id IN (SELECT id FROM messages WHERE user_id = ?)",
		userID,
	).Error)
	require.NoError(t, db.Exec("DELETE FROM messages WHERE user_id = ?", userID).Error)
	require.NoError(t, db.Exec("DELETE FROM devices WHERE id = ?", deviceID).Error)
}

// insertMySQLRow inserts one processed message row with the shared test
// recipient and returns the row id.
func insertMySQLRow(
	t *testing.T,
	db *gorm.DB,
	userID, deviceID, extID, typ, content string,
) uint64 {
	t.Helper()

	const sql = "INSERT INTO messages (user_id, device_id, ext_id, type, content, state, " +
		"with_delivery_report, priority, is_hashed, is_encrypted, created_at) " +
		"VALUES (?, ?, ?, ?, ?, 'Processed', 1, 0, 0, 0, UTC_TIMESTAMP(3))"
	require.NoError(t, db.Exec(sql, userID, deviceID, extID, typ, content).Error)

	var id uint64
	require.NoError(t, db.
		Raw("SELECT id FROM messages WHERE ext_id = ? AND device_id = ?", extID, deviceID).
		Scan(&id).Error)
	require.NoError(t, db.Exec(
		"INSERT INTO message_recipients (message_id, phone_number, state) VALUES (?, ?, 'Processed')",
		id, retentionPhone,
	).Error)
	return id
}

func insertMySQLDevice(t *testing.T, db *gorm.DB, userID, deviceID, authToken string) {
	t.Helper()

	require.NoError(t, db.Exec(
		"INSERT INTO devices (id, auth_token, user_id, state, last_seen) VALUES (?, ?, ?, 'Active', UTC_TIMESTAMP(3))",
		deviceID, authToken, userID,
	).Error)
}

func mysqlContent(t *testing.T, db *gorm.DB, extID string) string {
	t.Helper()

	var content string
	require.NoError(t, db.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error)
	return content
}

func mysqlIsHashed(t *testing.T, db *gorm.DB, extID string) bool {
	t.Helper()

	var hashed bool
	require.NoError(t, db.Raw("SELECT is_hashed FROM messages WHERE ext_id = ?", extID).Scan(&hashed).Error)
	return hashed
}

// TestHashProcessedPinnedVectorsMySQL pins the exact hash vectors against a
// real MySQL/MariaDB: an inline text row, a ref row whose text is the
// hashed field, and a ref row whose attachments JSON is the hashed field
// (COALESCE branch), plus the recipient phone hash and blob destruction.
func TestHashProcessedPinnedVectorsMySQL(t *testing.T) {
	t.Parallel()

	db := openMySQL(t)
	ctx := context.Background()

	const (
		userID     = "user-t5-vec"
		deviceID   = "dev-t5vec00000000001"
		authToken  = "t5vecauthtoken000001"
		inlineText = "t5-inline-vector"
		refText    = "t5-ref-vector"
	)
	purgeUser(t, db, userID, deviceID)
	t.Cleanup(func() { purgeUser(t, db, userID, deviceID) })
	insertMySQLDevice(t, db, userID, deviceID, authToken)

	inlineExtID := "t5-vec-inline"
	refExtID := "t5-vec-ref"
	attsExtID := "t5-vec-atts"

	inlineID := insertMySQLRow(t, db, userID, deviceID, inlineExtID, "Text",
		`{"text":"`+inlineText+`"}`)

	refContent := `{"text":"` + refText + `","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + refKey1 + `"}]}`
	refID := insertMySQLRow(t, db, userID, deviceID, refExtID, "Mms", refContent)

	attsContent := `{"attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + refKey2 + `"}]}`
	attsID := insertMySQLRow(t, db, userID, deviceID, attsExtID, "Mms", attsContent)

	root := t.TempDir()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + root},
		storage.NewMetrics(prometheus.NewRegistry()),
	)
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, refKey1, []byte("ref payload")))
	require.NoError(t, store.Put(ctx, refKey2, []byte("atts payload")))

	logCore, logs := observer.New(zap.ErrorLevel)
	svc := messages.NewRetentionService(
		messages.NewRepository(db),
		store,
		zap.New(logCore),
	)

	// Scope the run to this test's rows: parallel vector tests share the
	// database, and ids=nil would hash every eligible row in it.
	mysqlHashMu.Lock()
	rows, err := svc.HashProcessed(ctx, []uint64{inlineID, refID, attsID})
	mysqlHashMu.Unlock()
	require.NoError(t, err)
	require.NotZero(t, rows)
	require.Zero(t, logs.FilterMessage("failed to delete attachment blob").Len())

	// Inline vector: JSON_VALUE($.text) of the legacy shape, byte-unchanged
	// SQL behavior.
	require.Equal(t, sha256Hex(inlineText), mysqlContent(t, db, inlineExtID))
	require.True(t, mysqlIsHashed(t, db, inlineExtID))

	// Ref vector with text: the text field is the COALESCE hit, so the pin
	// is spacing-independent; the refs are gone with the content replace.
	require.Equal(t, sha256Hex(refText), mysqlContent(t, db, refExtID))
	require.True(t, mysqlIsHashed(t, db, refExtID))

	// Attachments-only ref: no text/data/subject, so JSON_EXTRACT of the
	// attachments is the hashed input - pin the branch by the 64-hex shape
	// (the exact serialization is dialect-owned).
	attsHash := mysqlContent(t, db, attsExtID)
	require.Regexp(t, `^[0-9a-f]{64}$`, attsHash)
	require.NotEqual(t, attsContent, attsHash)
	require.True(t, mysqlIsHashed(t, db, attsExtID))

	// Recipient phones hash with LEFT(SHA2(phone, 256), 16).
	var phone string
	const phoneSQL = "SELECT phone_number FROM message_recipients " +
		"WHERE message_id = (SELECT id FROM messages WHERE ext_id = ?)"
	require.NoError(t, db.Raw(phoneSQL, refExtID).Scan(&phone).Error)
	require.Equal(t, sha256Hex(retentionPhone)[:16], phone)

	// Both blobs are destroyed at hash time.
	require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(refKey1)))
	require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(refKey2)))
}

// TestHashProcessedExcludesRowWithFailedBlobDelete pins the failure path on
// the real statement: a row whose blob delete fails permanently is excluded
// from the hash update while every other eligible row hashes normally.
func TestHashProcessedExcludesRowWithFailedBlobDelete(t *testing.T) {
	t.Parallel()

	db := openMySQL(t)
	ctx := context.Background()

	const (
		userID    = "user-t5-excl"
		deviceID  = "dev-t5excl0000000001"
		authToken = "t5exclauthtoken00001"
		refText   = "t5-excl-ref"
	)
	purgeUser(t, db, userID, deviceID)
	t.Cleanup(func() { purgeUser(t, db, userID, deviceID) })
	insertMySQLDevice(t, db, userID, deviceID, authToken)

	inlineExtID := "t5-excl-inline"
	failExtID := "t5-excl-fail"
	okExtID := "t5-excl-ok"

	inlineID := insertMySQLRow(t, db, userID, deviceID, inlineExtID, "Text",
		`{"text":"t5-excl-inline"}`)

	failContent := `{"text":"` + refText + `","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + refKey1 + `"}]}`
	failID := insertMySQLRow(t, db, userID, deviceID, failExtID, "Mms", failContent)

	okContent := `{"text":"t5-excl-ok","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + refKey2 + `"}]}`
	okID := insertMySQLRow(t, db, userID, deviceID, okExtID, "Mms", okContent)

	root := t.TempDir()
	inner, err := storage.NewStore(
		storage.Config{URL: "file://" + root},
		storage.NewMetrics(prometheus.NewRegistry()),
	)
	require.NoError(t, err)
	require.NoError(t, inner.Put(ctx, refKey1, []byte("fail payload")))
	require.NoError(t, inner.Put(ctx, refKey2, []byte("ok payload")))
	store := &keyFailingStore{inner: inner, failKey: refKey1}

	logCore, logs := observer.New(zap.ErrorLevel)
	svc := messages.NewRetentionService(
		messages.NewRepository(db),
		store,
		zap.New(logCore),
	)

	// Scope the run to this test's rows: parallel vector tests share the
	// database, and ids=nil would hash every eligible row in it.
	mysqlHashMu.Lock()
	_, err = svc.HashProcessed(ctx, []uint64{inlineID, failID, okID})
	mysqlHashMu.Unlock()
	require.Error(t, err)
	require.ErrorContains(t, err, refKey1)
	require.GreaterOrEqual(t, store.failures, 2, "the failed key must be retried once")
	require.Equal(t, 1, logs.FilterMessage("failed to delete attachment blob").Len())

	// The failed row stays unhashed with its refs intact and its blob present.
	require.Equal(t, failContent, mysqlContent(t, db, failExtID))
	require.False(t, mysqlIsHashed(t, db, failExtID))
	require.FileExists(t, filepath.Join(root, filepath.FromSlash(refKey1)))

	// Every other eligible row hashes normally.
	require.Equal(t, sha256Hex("t5-excl-inline"), mysqlContent(t, db, inlineExtID))
	require.True(t, mysqlIsHashed(t, db, inlineExtID))
	require.Equal(t, sha256Hex("t5-excl-ok"), mysqlContent(t, db, okExtID))
	require.True(t, mysqlIsHashed(t, db, okExtID))
	require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(refKey2)))

	var count int64
	require.NoError(t, db.
		Raw("SELECT COUNT(*) FROM messages WHERE user_id = ? AND is_hashed = false", userID).
		Scan(&count).Error)
	require.Equal(t, int64(1), count, "exactly the failed row stays unhashed")
}
