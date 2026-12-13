package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"

	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/models"
	"github.com/fliaping/sandloom/internal/registry"
)

const (
	ddlLockKey          = 175011229 // 0x0A6E75A9D
	execHistoryBatchMax = 2000
)

type dialect int

const (
	dialectSQLite dialect = iota
	dialectPostgres
	dialectMySQL
)

// SQLStore implements MetadataStore on SQLite, PostgreSQL, and MySQL with exact Sandloom schema.
type SQLStore struct {
	settings *config.Settings
	db       *sql.DB
	readDB   *sql.DB // parallel read-only pool for SQLite WAL; aliases db otherwise
	dialect  dialect
	backend  string
	dbName   string
	dsn      string

	// Single-process SQLite route cache (strongly consistent: invalidated on every write).
	cacheMu    sync.RWMutex
	routeCache map[string]*models.Route
}

func cloneRoute(r *models.Route) *models.Route {
	if r == nil {
		return nil
	}
	cp := *r
	if len(r.LifecycleHistory) > 0 {
		cp.LifecycleHistory = append([]models.LifecycleAuditEntry(nil), r.LifecycleHistory...)
	}
	return &cp
}

func (s *SQLStore) invalidateRoute(sandboxID string) {
	if s.dialect != dialectSQLite {
		return
	}
	s.cacheMu.Lock()
	delete(s.routeCache, sandboxID)
	s.cacheMu.Unlock()
}

func (s *SQLStore) clearRouteCache() {
	if s.dialect != dialectSQLite {
		return
	}
	s.cacheMu.Lock()
	clear(s.routeCache)
	s.cacheMu.Unlock()
}

// NewSQLStore parses the configured database URL and prepares a SQLStore.
func NewSQLStore(settings *config.Settings) (*SQLStore, error) {
	if settings.MetadataBackend != "auto" && settings.MetadataBackend != "sqlalchemy" && settings.MetadataBackend != "sql" {
		return nil, fmt.Errorf("plugin %q in 'agent_sandbox.metadata_stores' is not installed", settings.MetadataBackend)
	}
	raw := settings.ResolvedDatabaseURL()
	d, backend, dbName, dsn, err := parseDatabaseURL(raw, settings)
	if err != nil {
		return nil, err
	}
	return &SQLStore{
		settings:   settings,
		dialect:    d,
		backend:    backend,
		dbName:     dbName,
		dsn:        dsn,
		routeCache: make(map[string]*models.Route),
	}, nil
}

func parseDatabaseURL(raw string, settings *config.Settings) (dialect, string, string, string, error) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(lower, "sqlite"):
		// Formats: sqlite+aiosqlite:///./data/agent-sandbox.db, sqlite:///:memory:, sqlite:///abs/path
		idx := strings.Index(raw, "://")
		rest := ""
		if idx >= 0 {
			rest = raw[idx+3:]
		}
		path := strings.TrimPrefix(rest, "/")
		if strings.HasPrefix(rest, "////") {
			path = "/" + strings.TrimPrefix(rest, "////")
		} else if strings.HasPrefix(rest, "//") {
			// sqlite:////abs -> /abs ; sqlite:///./rel -> ./rel ; sqlite:///abs -> /abs
			if strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "/.") && !strings.HasPrefix(rest, "/:memory:") {
				path = rest
			}
		}
		// Match SQLAlchemy URL semantics:
		// sqlite:///relative/path -> relative/path (3 slashes)
		// sqlite:////absolute/path -> /absolute/path (4 slashes)
		// sqlite:///:memory: -> :memory:
		if idx >= 0 {
			afterScheme := raw[idx+3:]
			switch {
			case strings.HasPrefix(afterScheme, "//"):
				path = afterScheme[1:]
			case strings.HasPrefix(afterScheme, "/"):
				path = afterScheme[1:]
			default:
				path = afterScheme
			}
		}
		if path == "" || path == ":memory:" {
			return dialectSQLite, "sqlite", ":memory:", ":memory:?_busy_timeout=15000", nil
		}
		dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=15000&_synchronous=NORMAL", path)
		return dialectSQLite, "sqlite", path, dsn, nil

	case strings.HasPrefix(lower, "postgres"):
		normalized := raw
		for _, prefix := range []string{"postgresql+asyncpg://", "postgresql+psycopg://", "postgresql+psycopg2://"} {
			if strings.HasPrefix(lower, prefix) {
				normalized = "postgres://" + raw[len(prefix):]
				break
			}
		}
		u, err := url.Parse(normalized)
		if err != nil {
			return 0, "", "", "", fmt.Errorf("invalid postgres URL: %w", err)
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		return dialectPostgres, "postgresql", dbName, normalized, nil

	case strings.HasPrefix(lower, "mysql"):
		normalized := raw
		for _, prefix := range []string{"mysql+aiomysql://", "mysql+pymysql://"} {
			if strings.HasPrefix(lower, prefix) {
				normalized = "mysql://" + raw[len(prefix):]
				break
			}
		}
		u, err := url.Parse(normalized)
		if err != nil {
			return 0, "", "", "", fmt.Errorf("invalid mysql URL: %w", err)
		}
		userPass := ""
		if u.User != nil {
			if p, ok := u.User.Password(); ok {
				userPass = u.User.Username() + ":" + p + "@"
			} else {
				userPass = u.User.Username() + "@"
			}
		}
		host := u.Host
		if !strings.Contains(host, ":") {
			host += ":3306"
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		q := u.Query()
		q.Set("parseTime", "true")
		q.Set("loc", "UTC")
		q.Set("timeout", fmt.Sprintf("%ds", settings.MySQLConnectTimeoutSeconds))
		dsn := fmt.Sprintf("%stcp(%s)/%s?%s", userPass, host, dbName, q.Encode())
		return dialectMySQL, "mysql", dbName, dsn, nil

	default:
		return 0, "", "", "", fmt.Errorf("unsupported database backend in URL: %q", raw)
	}
}

func (s *SQLStore) Describe() map[string]string {
	source := "default-sqlite"
	if strings.TrimSpace(s.settings.DatabaseURL) != "" {
		source = "url"
	}
	return map[string]string{
		"backend":  s.backend,
		"database": s.dbName,
		"source":   source,
	}
}

func (s *SQLStore) Connect(ctx context.Context) error {
	var driver string
	switch s.dialect {
	case dialectSQLite:
		driver = "sqlite3"
		if s.dbName != ":memory:" {
			if err := os.MkdirAll(filepath.Dir(s.dbName), 0o755); err != nil {
				return err
			}
		}
	case dialectPostgres:
		driver = "pgx"
	case dialectMySQL:
		driver = "mysql"
	}

	db, err := sql.Open(driver, s.dsn)
	if err != nil {
		return err
	}
	if s.dialect == dialectSQLite {
		// Single writer connection eliminates SQLITE_BUSY under concurrent goroutines while WAL serves reads fast.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(32)
		db.SetMaxIdleConns(8)
		db.SetConnMaxLifetime(time.Duration(s.settings.MySQLPoolRecycleSeconds) * time.Second)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return err
	}
	s.db = db

	if s.dialect == dialectSQLite {
		for _, pragma := range []string{
			"PRAGMA journal_mode=WAL",
			"PRAGMA busy_timeout=15000",
			"PRAGMA synchronous=NORMAL",
			"PRAGMA temp_store=MEMORY",
			"PRAGMA cache_size=-32000",
			"PRAGMA mmap_size=67108864",
		} {
			if _, err := s.db.ExecContext(ctx, pragma); err != nil {
				_ = s.Close()
				return err
			}
		}
	}

	autoDDL := s.dialect == dialectSQLite
	if s.settings.DatabaseAutoDDL != nil {
		autoDDL = *s.settings.DatabaseAutoDDL
	}
	if autoDDL {
		if err := s.applyDDL(ctx); err != nil {
			_ = s.Close()
			return err
		}
	}
	if err := s.assertSchemaCurrent(ctx); err != nil {
		_ = s.Close()
		return err
	}

	s.readDB = s.db
	if s.dialect == dialectSQLite && s.dbName != ":memory:" {
		sep := "?"
		if strings.Contains(s.dsn, "?") {
			sep = "&"
		}
		if rdb, err := sql.Open("sqlite3", s.dsn+sep+"mode=ro&_query_only=1"); err == nil {
			rdb.SetMaxOpenConns(16)
			rdb.SetMaxIdleConns(8)
			if rdb.PingContext(ctx) == nil {
				_, _ = rdb.ExecContext(ctx, "PRAGMA busy_timeout=15000")
				_, _ = rdb.ExecContext(ctx, "PRAGMA temp_store=MEMORY")
				_, _ = rdb.ExecContext(ctx, "PRAGMA cache_size=-32000")
				_, _ = rdb.ExecContext(ctx, "PRAGMA mmap_size=67108864")
				s.readDB = rdb
			} else {
				_ = rdb.Close()
			}
		}
	}
	return nil
}

func (s *SQLStore) Close() error {
	if s.readDB != nil && s.readDB != s.db {
		_ = s.readDB.Close()
		s.readDB = nil
	}
	if s.db != nil {
		err := s.db.Close()
		s.db = nil
		s.readDB = nil
		return err
	}
	return nil
}

func (s *SQLStore) q(query string) string {
	if s.dialect != dialectPostgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	arg := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			fmt.Fprintf(&b, "$%d", arg)
			arg++
		} else {
			b.WriteByte(query[i])
		}
	}
	return b.String()
}

func (s *SQLStore) forUpdate() string {
	if s.dialect == dialectSQLite {
		return ""
	}
	return " FOR UPDATE"
}

func (s *SQLStore) applyDDL(ctx context.Context) error {
	stmts := s.ddlStatements()
	switch s.dialect {
	case dialectPostgres:
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", ddlLockKey); err != nil {
			return err
		}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return tx.Commit()

	case dialectMySQL:
		lockName := fmt.Sprintf("agent-sandbox-ddl-%d", ddlLockKey)
		var got sql.NullInt64
		if err := s.db.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", lockName).Scan(&got); err != nil {
			return err
		}
		if !got.Valid || got.Int64 != 1 {
			return errors.New("could not acquire MySQL DDL advisory lock")
		}
		defer func() {
			_, _ = s.db.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", lockName)
		}()
		for _, stmt := range stmts {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				if !strings.Contains(strings.ToLower(err.Error()), "duplicate key name") {
					return err
				}
			}
		}
		return nil

	default: // SQLite
		for _, stmt := range stmts {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}
}

func (s *SQLStore) ddlStatements() []string {
	ts := "TIMESTAMP"
	textCol := "TEXT"
	boolCol := "BOOLEAN"
	jsonCol := "JSON"
	if s.dialect == dialectMySQL {
		ts = "DATETIME(6)"
		textCol = "MEDIUMTEXT"
		boolCol = "TINYINT(1)"
	}
	if s.dialect == dialectSQLite {
		jsonCol = "TEXT"
	}
	createIdx := "CREATE INDEX IF NOT EXISTS"
	if s.dialect == dialectMySQL {
		createIdx = "CREATE INDEX"
	}
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS agent_sandbox_worker (
			worker_id VARCHAR(128) PRIMARY KEY,
			worker_epoch VARCHAR(64) NOT NULL,
			endpoint VARCHAR(512) NOT NULL,
			status VARCHAR(32) NOT NULL,
			capacity INTEGER NOT NULL,
			running_sessions INTEGER NOT NULL DEFAULT 0,
			profile_hash VARCHAR(191) NOT NULL,
			heartbeat_at %s NOT NULL,
			started_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, ts, ts),
		fmt.Sprintf(`%s idx_agent_sandbox_worker_heartbeat ON agent_sandbox_worker (status, heartbeat_at)`, createIdx),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS agent_sandbox_route (
			sandbox_id VARCHAR(128) PRIMARY KEY,
			workspace_scope_id VARCHAR(191) NOT NULL,
			worker_id VARCHAR(128) NULL,
			worker_epoch VARCHAR(64) NULL,
			generation BIGINT NOT NULL DEFAULT 1,
			sandbox_uid INTEGER NOT NULL,
			profile_id VARCHAR(64) NOT NULL,
			profile_hash VARCHAR(191) NOT NULL,
			status VARCHAR(32) NOT NULL,
			storage_mode VARCHAR(16) NOT NULL,
			active_exec_id VARCHAR(128) NULL,
			last_active_at %s NOT NULL,
			generation_started_at %s NOT NULL,
			generation_created_by VARCHAR(255) NULL,
			ready_at %s NULL,
			last_released_generation BIGINT NULL,
			last_released_at %s NULL,
			last_release_reason VARCHAR(32) NULL,
			last_released_by VARCHAR(255) NULL,
			last_lifetime_ms BIGINT NULL,
			lifecycle_count INTEGER NOT NULL DEFAULT 1,
			total_lifetime_ms BIGINT NOT NULL DEFAULT 0,
			lifecycle_history_json %s NULL,
			created_at %s NOT NULL,
			updated_at %s NOT NULL,
			CONSTRAINT uniq_agent_sandbox_uid UNIQUE (sandbox_uid)
		)`, ts, ts, ts, ts, jsonCol, ts, ts),
		fmt.Sprintf(`%s idx_agent_sandbox_route_scope ON agent_sandbox_route (workspace_scope_id)`, createIdx),
		fmt.Sprintf(`%s idx_agent_sandbox_route_worker ON agent_sandbox_route (worker_id, status)`, createIdx),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS agent_sandbox_exec (
			sandbox_id VARCHAR(128) NOT NULL,
			exec_id VARCHAR(128) NOT NULL,
			generation BIGINT NOT NULL,
			worker_id VARCHAR(128) NOT NULL,
			status VARCHAR(32) NOT NULL,
			command_json %s NOT NULL,
			exec_scope VARCHAR(128) NULL,
			exit_code INTEGER NULL,
			stdout_text %s NULL,
			stderr_text %s NULL,
			truncated %s NOT NULL DEFAULT FALSE,
			started_at %s NULL,
			finished_at %s NULL,
			created_at %s NOT NULL,
			PRIMARY KEY (sandbox_id, exec_id)
		)`, jsonCol, textCol, textCol, boolCol, ts, ts, ts),
		fmt.Sprintf(`%s idx_agent_sandbox_exec_status ON agent_sandbox_exec (sandbox_id, status)`, createIdx),
	}
}

func (s *SQLStore) assertSchemaCurrent(ctx context.Context) error {
	expected := map[string][]string{
		"agent_sandbox_worker": {
			"worker_id", "worker_epoch", "endpoint", "status", "capacity",
			"running_sessions", "profile_hash", "heartbeat_at", "started_at", "updated_at",
		},
		"agent_sandbox_route": {
			"sandbox_id", "workspace_scope_id", "worker_id", "worker_epoch", "generation",
			"sandbox_uid", "profile_id", "profile_hash", "status", "storage_mode",
			"active_exec_id", "last_active_at", "generation_started_at", "generation_created_by",
			"ready_at", "last_released_generation", "last_released_at", "last_release_reason",
			"last_released_by", "last_lifetime_ms", "lifecycle_count", "total_lifetime_ms",
			"lifecycle_history_json", "created_at", "updated_at",
		},
		"agent_sandbox_exec": {
			"sandbox_id", "exec_id", "generation", "worker_id", "status", "command_json",
			"exec_scope", "exit_code", "stdout_text", "stderr_text", "truncated",
			"started_at", "finished_at", "created_at",
		},
	}
	for table, cols := range expected {
		live, err := s.tableColumns(ctx, table)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			return fmt.Errorf("missing required table %s (run DDL or enable SANDBOX_DATABASE_AUTO_DDL=true)", table)
		}
		for _, col := range cols {
			if _, ok := live[col]; !ok {
				return fmt.Errorf("schema drift: table %s is missing column %s", table, col)
			}
		}
	}
	return nil
}

func (s *SQLStore) tableColumns(ctx context.Context, table string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	switch s.dialect {
	case dialectSQLite:
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull int
			var dflt sql.NullString
			var pk int
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return nil, err
			}
			out[strings.ToLower(name)] = struct{}{}
		}
		return out, rows.Err()
	case dialectPostgres:
		rows, err := s.db.QueryContext(ctx,
			"SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1", table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			out[strings.ToLower(name)] = struct{}{}
		}
		return out, rows.Err()
	default: // MySQL
		rows, err := s.db.QueryContext(ctx,
			"SELECT column_name FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?", table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			out[strings.ToLower(name)] = struct{}{}
		}
		return out, rows.Err()
	}
}

func isIntegrityError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") ||
		strings.Contains(msg, "duplicate") ||
		strings.Contains(msg, "constraint") ||
		strings.Contains(msg, "23505") ||
		strings.Contains(msg, "1062")
}

// ── Worker Upsert ──

func (s *SQLStore) UpsertWorker(ctx context.Context, workerID, epoch, endpoint, status string, running int) error {
	now := models.UtcNow()
	doUpdate := func() (int64, error) {
		res, err := s.db.ExecContext(ctx, s.q(`
			UPDATE agent_sandbox_worker
			SET worker_epoch=?, endpoint=?, status=?, capacity=?, running_sessions=?,
			    profile_hash=?, heartbeat_at=?, updated_at=?
			WHERE worker_id=?`),
			epoch, endpoint, status, s.settings.WorkerCapacity, running,
			s.settings.ProfileHash, now, now, workerID)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	n, err := doUpdate()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, s.q(`
		INSERT INTO agent_sandbox_worker
		(worker_id, worker_epoch, endpoint, status, capacity, running_sessions, profile_hash, heartbeat_at, started_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		workerID, epoch, endpoint, status, s.settings.WorkerCapacity, running, s.settings.ProfileHash, now, now, now)
	if isIntegrityError(err) {
		_, err = doUpdate()
	}
	return err
}

// ── Route scanning ──

const routeSelectCols = `
	sandbox_id, workspace_scope_id, worker_id, worker_epoch, generation, sandbox_uid,
	profile_id, profile_hash, status, storage_mode, last_active_at, created_at, updated_at,
	generation_started_at, generation_created_by, ready_at, last_released_generation,
	last_released_at, last_release_reason, last_released_by, last_lifetime_ms,
	lifecycle_count, total_lifetime_ms, lifecycle_history_json`

type scanner interface {
	Scan(dest ...any) error
}

func scanRoute(row scanner) (*models.Route, error) {
	var (
		r          models.Route
		wid, wep   sql.NullString
		createdBy  sql.NullString
		relReason  sql.NullString
		relBy      sql.NullString
		relGen     sql.NullInt64
		relLife    sql.NullInt64
		lastActive sql.NullTime
		createdAt  sql.NullTime
		updatedAt  sql.NullTime
		genStart   sql.NullTime
		readyAt    sql.NullTime
		relAt      sql.NullTime
		histRaw    []byte
	)
	err := row.Scan(
		&r.SandboxID, &r.WorkspaceScopeID, &wid, &wep, &r.Generation, &r.SandboxUID,
		&r.ProfileID, &r.ProfileHash, &r.Status, &r.StorageMode, &lastActive, &createdAt, &updatedAt,
		&genStart, &createdBy, &readyAt, &relGen,
		&relAt, &relReason, &relBy, &relLife,
		&r.LifecycleCount, &r.TotalLifetimeMS, &histRaw,
	)
	if err != nil {
		return nil, err
	}
	if wid.Valid && wid.String != "" {
		v := wid.String
		r.WorkerID = &v
	}
	if wep.Valid && wep.String != "" {
		v := wep.String
		r.WorkerEpoch = &v
	}
	if lastActive.Valid {
		t := lastActive.Time.UTC()
		r.LastActiveAt = &t
	}
	if createdAt.Valid {
		t := createdAt.Time.UTC()
		r.CreatedAt = &t
	}
	if updatedAt.Valid {
		t := updatedAt.Time.UTC()
		r.UpdatedAt = &t
	}
	if genStart.Valid {
		t := genStart.Time.UTC()
		r.GenerationStartedAt = &t
	} else if r.CreatedAt != nil {
		t := *r.CreatedAt
		r.GenerationStartedAt = &t
	}
	if createdBy.Valid && createdBy.String != "" {
		v := createdBy.String
		r.GenerationCreatedBy = &v
	} else {
		v := "workspace:" + r.WorkspaceScopeID
		r.GenerationCreatedBy = &v
	}
	if readyAt.Valid {
		t := readyAt.Time.UTC()
		r.ReadyAt = &t
	}
	if relGen.Valid {
		v := relGen.Int64
		r.LastReleasedGeneration = &v
	}
	if relAt.Valid {
		t := relAt.Time.UTC()
		r.LastReleasedAt = &t
	}
	if relReason.Valid && relReason.String != "" {
		v := relReason.String
		r.LastReleaseReason = &v
	}
	if relBy.Valid && relBy.String != "" {
		v := relBy.String
		r.LastReleasedBy = &v
	}
	if relLife.Valid {
		v := relLife.Int64
		r.LastLifetimeMS = &v
	}
	if r.LifecycleCount < 1 {
		r.LifecycleCount = 1
	}
	r.LifecycleHistory = models.BoundedLifecycleHistory(histRaw, nil, models.UtcNow())
	return &r, nil
}

func (s *SQLStore) FindRoute(ctx context.Context, sandboxID string) (*models.Route, error) {
	if s.dialect == dialectSQLite {
		s.cacheMu.RLock()
		if cached, ok := s.routeCache[sandboxID]; ok {
			s.cacheMu.RUnlock()
			return cloneRoute(cached), nil
		}
		s.cacheMu.RUnlock()
	}
	row := s.readDB.QueryRowContext(ctx, s.q("SELECT "+routeSelectCols+" FROM agent_sandbox_route WHERE sandbox_id=?"), sandboxID)
	r, err := scanRoute(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil && s.dialect == dialectSQLite {
		s.cacheMu.Lock()
		s.routeCache[sandboxID] = cloneRoute(r)
		s.cacheMu.Unlock()
	}
	return r, err
}

func (s *SQLStore) CreateRoute(ctx context.Context, sandboxID, workspaceScopeID string, worker *registry.WorkerInfo) (*models.Route, error) {
	storageMode := s.settings.StorageMode()
	span := s.settings.UIDEnd - s.settings.UIDStart + 1
	if span < 1 {
		return nil, errors.New("Sandbox UID pool is exhausted")
	}
	for range 50 {
		now := models.UtcNow()
		uid := s.settings.UIDStart + rand.IntN(span)
		_, err := s.db.ExecContext(ctx, s.q(`
			INSERT INTO agent_sandbox_route (
				sandbox_id, workspace_scope_id, worker_id, worker_epoch, generation, sandbox_uid,
				profile_id, profile_hash, status, storage_mode, last_active_at, generation_started_at,
				generation_created_by, lifecycle_count, total_lifetime_ms, lifecycle_history_json,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, 1, ?, ?, ?, 'ASSIGNED', ?, ?, ?, ?, 1, 0, '[]', ?, ?)`),
			sandboxID, workspaceScopeID, worker.WorkerID, worker.WorkerEpoch, uid,
			s.settings.ProfileID, s.settings.ProfileHash, storageMode, now, now,
			"workspace:"+workspaceScopeID, now, now)
		if err != nil {
			if isIntegrityError(err) {
				existing, findErr := s.FindRoute(ctx, sandboxID)
				if findErr != nil {
					return nil, findErr
				}
				if existing != nil {
					return existing, nil
				}
				continue
			}
			return nil, err
		}
		s.invalidateRoute(sandboxID)
		return s.FindRoute(ctx, sandboxID)
	}
	return nil, errors.New("Sandbox UID pool is exhausted")
}

func (s *SQLStore) ReassignRoute(ctx context.Context, route *models.Route, worker *registry.WorkerInfo, profileHash, reason, createdBy string) (*models.Route, error) {
	newHash := profileHash
	if newHash == "" {
		newHash = route.ProfileHash
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := scanRoute(tx.QueryRowContext(ctx,
		s.q("SELECT "+routeSelectCols+" FROM agent_sandbox_route WHERE sandbox_id=? AND generation=?"+s.forUpdate()),
		route.SandboxID, route.Generation))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		found, ferr := s.FindRoute(ctx, route.SandboxID)
		if ferr != nil {
			return nil, ferr
		}
		if found == nil {
			return nil, errors.New("Sandbox route disappeared during reassignment")
		}
		return found, nil
	}
	if err != nil {
		return nil, err
	}

	now := models.UtcNow()
	histRaw, _ := json.Marshal(current.LifecycleHistory)
	var event *models.LifecycleAuditEntry
	lastRelGen := current.LastReleasedGeneration
	lastRelAt := current.LastReleasedAt
	lastRelReason := current.LastReleaseReason
	lastRelBy := current.LastReleasedBy
	lastLife := current.LastLifetimeMS
	totalLife := current.TotalLifetimeMS

	if current.Status != "RELEASED" {
		ev := models.CompletedLifecycle(current, now, reason, "system:route-reassign")
		event = &ev
		g := current.Generation
		lastRelGen = &g
		lastRelAt = &now
		rCopy := reason
		lastRelReason = &rCopy
		by := "system:route-reassign"
		lastRelBy = &by
		lm := ev.LifetimeMS
		lastLife = &lm
		totalLife += lm
	}
	newHist := models.BoundedLifecycleHistory(histRaw, event, now)
	newHistJSON, _ := json.Marshal(newHist)

	res, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET worker_id=?, worker_epoch=?, profile_hash=?, generation=?, status='ASSIGNED',
		    active_exec_id=NULL, last_active_at=?, generation_started_at=?, generation_created_by=?,
		    ready_at=NULL, last_released_generation=?, last_released_at=?, last_release_reason=?,
		    last_released_by=?, last_lifetime_ms=?, lifecycle_count=?, total_lifetime_ms=?,
		    lifecycle_history_json=?, updated_at=?
		WHERE sandbox_id=? AND generation=?`),
		worker.WorkerID, worker.WorkerEpoch, newHash, current.Generation+1, now, now, createdBy,
		lastRelGen, lastRelAt, lastRelReason, lastRelBy, lastLife,
		current.LifecycleCount+1, totalLife, string(newHistJSON), now,
		route.SandboxID, route.Generation)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if _, err := tx.ExecContext(ctx, s.q(`
			UPDATE agent_sandbox_exec SET status='WORKER_LOST', finished_at=?
			WHERE sandbox_id=? AND generation=? AND status='RUNNING'`),
			now, route.SandboxID, route.Generation); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.invalidateRoute(route.SandboxID)
	found, err := s.FindRoute(ctx, route.SandboxID)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errors.New("Sandbox route disappeared during reassignment")
	}
	return found, nil
}

func (s *SQLStore) MarkRouteReady(ctx context.Context, sandboxID string, generation int64, workerID, workerEpoch string) error {
	now := models.UtcNow()
	res, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET status='READY', last_active_at=?, ready_at=COALESCE(ready_at, ?), updated_at=?
		WHERE sandbox_id=? AND generation=? AND worker_id=? AND worker_epoch=?
		  AND status IN ('ASSIGNED', 'READY')`),
		now, now, now, sandboxID, generation, workerID, workerEpoch)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("STALE_SANDBOX_ROUTE")
	}
	s.invalidateRoute(sandboxID)
	return nil
}

func (s *SQLStore) TouchRoute(ctx context.Context, sandboxID string, generation int64) error {
	now := models.UtcNow()
	_, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=?
		  AND status NOT IN ('RELEASED', 'RELEASING', 'SUSPENDING', 'SUSPENDED')`),
		now, now, sandboxID, generation)
	if err == nil {
		s.invalidateRoute(sandboxID)
	}
	return err
}

func (s *SQLStore) BeginRelease(ctx context.Context, sandboxID string, generation int64) (bool, error) {
	now := models.UtcNow()
	res, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET status='RELEASING', last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=?
		  AND active_exec_id IS NULL
		  AND status NOT IN ('RELEASED', 'RELEASING')`),
		now, now, sandboxID, generation)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		s.invalidateRoute(sandboxID)
		return true, nil
	}
	current, err := s.FindRoute(ctx, sandboxID)
	if err != nil {
		return false, err
	}
	if current == nil || current.Generation != generation {
		return false, errors.New("STALE_SANDBOX_GENERATION")
	}
	if current.Status == "RELEASED" {
		return false, nil
	}
	if current.Status == "RELEASING" {
		return true, nil
	}
	return false, errors.New("SANDBOX_BUSY_OR_STALE")
}

func (s *SQLStore) ReleaseRoute(ctx context.Context, sandboxID string, generation int64, reason, releasedBy string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := scanRoute(tx.QueryRowContext(ctx,
		s.q("SELECT "+routeSelectCols+" FROM agent_sandbox_route WHERE sandbox_id=? AND generation=? AND status='RELEASING'"+s.forUpdate()),
		sandboxID, generation))
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("STALE_SANDBOX_GENERATION")
	}
	if err != nil {
		return err
	}
	now := models.UtcNow()
	ev := models.CompletedLifecycle(current, now, reason, releasedBy)
	histRaw, _ := json.Marshal(current.LifecycleHistory)
	newHist := models.BoundedLifecycleHistory(histRaw, &ev, now)
	newHistJSON, _ := json.Marshal(newHist)

	res, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET status='RELEASED', active_exec_id=NULL,
		    last_released_generation=?, last_released_at=?, last_release_reason=?, last_released_by=?,
		    last_lifetime_ms=?, total_lifetime_ms=?, generation=?, last_active_at=?,
		    lifecycle_history_json=?, updated_at=?
		WHERE sandbox_id=? AND generation=? AND status='RELEASING'`),
		generation, now, reason, releasedBy,
		ev.LifetimeMS, current.TotalLifetimeMS+ev.LifetimeMS, generation+1, now,
		string(newHistJSON), now,
		sandboxID, generation)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("STALE_SANDBOX_GENERATION")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateRoute(sandboxID)
	return nil
}

func (s *SQLStore) BeginWorkerLostRelease(ctx context.Context, route *models.Route) (bool, error) {
	if route.WorkerID == nil || route.WorkerEpoch == nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := models.UtcNow()
	res, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET status='RELEASING', active_exec_id=NULL, last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=? AND worker_id=? AND worker_epoch=?
		  AND status='RUNNING' AND active_exec_id IS NOT NULL`),
		now, now, route.SandboxID, route.Generation, *route.WorkerID, *route.WorkerEpoch)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_exec SET status='WORKER_LOST', finished_at=?
		WHERE sandbox_id=? AND generation=? AND status='RUNNING'`),
		now, route.SandboxID, route.Generation); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.invalidateRoute(route.SandboxID)
	return true, nil
}

// ── Exec lifecycle ──

func scanExec(row scanner, includeOutput bool) (*models.ExecRecord, error) {
	var (
		rec        models.ExecRecord
		cmdRaw     []byte
		scope      sql.NullString
		exitCode   sql.NullInt64
		stdoutText sql.NullString
		stderrText sql.NullString
		startedAt  sql.NullTime
		finishedAt sql.NullTime
		createdAt  sql.NullTime
		err        error
	)
	if includeOutput {
		err = row.Scan(
			&rec.SandboxID, &rec.ExecID, &rec.Generation, &rec.WorkerID, &rec.Status,
			&cmdRaw, &scope, &exitCode, &stdoutText, &stderrText, &rec.Truncated,
			&startedAt, &finishedAt, &createdAt,
		)
	} else {
		err = row.Scan(
			&rec.SandboxID, &rec.ExecID, &rec.Generation, &rec.WorkerID, &rec.Status,
			&cmdRaw, &scope, &exitCode, &rec.Truncated,
			&startedAt, &finishedAt, &createdAt,
		)
	}
	if err != nil {
		return nil, err
	}
	rec.CommandJSON = string(cmdRaw)
	rec.Command = map[string]any{}
	_ = json.Unmarshal(cmdRaw, &rec.Command)
	if scope.Valid && scope.String != "" {
		v := scope.String
		rec.ExecScope = &v
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		rec.ExitCode = &v
	}
	if stdoutText.Valid {
		rec.StdoutText = stdoutText.String
	}
	if stderrText.Valid {
		rec.StderrText = stderrText.String
	}
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		rec.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		rec.FinishedAt = &t
	}
	if createdAt.Valid {
		t := createdAt.Time.UTC()
		rec.CreatedAt = &t
	}
	return &rec, nil
}

const execSelectAllCols = `sandbox_id, exec_id, generation, worker_id, status, command_json, exec_scope, exit_code, stdout_text, stderr_text, truncated, started_at, finished_at, created_at`
const execSelectMetaCols = `sandbox_id, exec_id, generation, worker_id, status, command_json, exec_scope, exit_code, truncated, started_at, finished_at, created_at`

func (s *SQLStore) BeginExec(ctx context.Context, sandboxID, execID string, generation int64, workerID, commandJSON string, execScope *string) (*models.ExecRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Idempotency check
	existing, err := scanExec(tx.QueryRowContext(ctx,
		s.q("SELECT "+execSelectAllCols+" FROM agent_sandbox_exec WHERE sandbox_id=? AND exec_id=?"),
		sandboxID, execID), true)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// 2. Lock route row
	var routeGen int64
	var routeStatus string
	err = tx.QueryRowContext(ctx,
		s.q("SELECT generation, status FROM agent_sandbox_route WHERE sandbox_id=?"+s.forUpdate()),
		sandboxID).Scan(&routeGen, &routeStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	if err != nil {
		return nil, err
	}
	if routeGen == generation && (routeStatus == "SUSPENDING" || routeStatus == "SUSPENDED") {
		return nil, errors.New("SANDBOX_SUSPENDED")
	}
	if routeGen != generation || (routeStatus != "ASSIGNED" && routeStatus != "READY" && routeStatus != "RUNNING") {
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}

	// 3. Check running execs & scope conflict
	rows, err := tx.QueryContext(ctx, s.q(`
		SELECT exec_id, exec_scope, command_json FROM agent_sandbox_exec
		WHERE sandbox_id=? AND generation=? AND status='RUNNING' ORDER BY started_at`),
		sandboxID, generation)
	if err != nil {
		return nil, err
	}
	var runningCount int
	var conflict bool
	for rows.Next() {
		var rid string
		var rscope sql.NullString
		var rcmd []byte
		if err := rows.Scan(&rid, &rscope, &rcmd); err != nil {
			_ = rows.Close()
			return nil, err
		}
		runningCount++
		effScope := ""
		if rscope.Valid && rscope.String != "" {
			effScope = rscope.String
		} else {
			var m map[string]any
			if json.Unmarshal(rcmd, &m) == nil {
				if sv, ok := m["exec_scope"].(string); ok {
					effScope = sv
				}
			}
		}
		if execScope == nil || *execScope == "" || effScope == "" || effScope == *execScope {
			conflict = true
		}
	}
	_ = rows.Close()
	if runningCount >= s.settings.MaxParallelExecsPerSandbox {
		return nil, errors.New("SANDBOX_PARALLEL_EXEC_LIMIT")
	}
	if conflict {
		return nil, errors.New("SANDBOX_EXEC_SCOPE_BUSY")
	}

	// 4. Insert exec row
	now := models.UtcNow()
	_, err = tx.ExecContext(ctx, s.q(`
		INSERT INTO agent_sandbox_exec
		(sandbox_id, exec_id, generation, worker_id, status, command_json, exec_scope, truncated, started_at, created_at)
		VALUES (?, ?, ?, ?, 'RUNNING', ?, ?, FALSE, ?, ?)`),
		sandboxID, execID, generation, workerID, commandJSON, execScope, now, now)
	if err != nil {
		return nil, err
	}

	// 5. Conditional route update
	res, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET active_exec_id=COALESCE(active_exec_id, ?), status='RUNNING', last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=? AND status IN ('ASSIGNED', 'READY', 'RUNNING')`),
		execID, now, now, sandboxID, generation)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		var st string
		if tx.QueryRowContext(ctx, s.q("SELECT status FROM agent_sandbox_route WHERE sandbox_id=? AND generation=?"), sandboxID, generation).Scan(&st) == nil {
			if st == "SUSPENDING" || st == "SUSPENDED" {
				return nil, errors.New("SANDBOX_SUSPENDED")
			}
		}
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.invalidateRoute(sandboxID)
	return nil, nil
}

func (s *SQLStore) FinishExec(ctx context.Context, sandboxID, execID, status string, exitCode *int, stdout, stderr string, truncated bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var execGen int64
	if err := tx.QueryRowContext(ctx, s.q("SELECT generation FROM agent_sandbox_exec WHERE sandbox_id=? AND exec_id=?"), sandboxID, execID).Scan(&execGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var routeGen int64
	if err := tx.QueryRowContext(ctx, s.q("SELECT generation FROM agent_sandbox_route WHERE sandbox_id=?"+s.forUpdate()), sandboxID).Scan(&routeGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if routeGen != execGen {
		return nil
	}
	now := models.UtcNow()
	if _, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_exec
		SET status=?, exit_code=?, stdout_text=?, stderr_text=?, truncated=?, finished_at=?
		WHERE sandbox_id=? AND exec_id=?`),
		status, exitCode, stdout, stderr, truncated, now, sandboxID, execID); err != nil {
		return err
	}
	var nextExec sql.NullString
	_ = tx.QueryRowContext(ctx, s.q(`
		SELECT exec_id FROM agent_sandbox_exec
		WHERE sandbox_id=? AND generation=? AND status='RUNNING' ORDER BY started_at LIMIT 1`),
		sandboxID, execGen).Scan(&nextExec)
	nextStatus := "READY"
	var activeArg any = nil
	if nextExec.Valid && nextExec.String != "" {
		nextStatus = "RUNNING"
		activeArg = nextExec.String
	}
	if _, err := tx.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET active_exec_id=?, status=?, last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=? AND status IN ('ASSIGNED', 'READY', 'RUNNING')`),
		activeArg, nextStatus, now, now, sandboxID, execGen); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateRoute(sandboxID)
	return nil
}

func (s *SQLStore) GetExec(ctx context.Context, sandboxID, execID string) (*models.ExecRecord, error) {
	rec, err := scanExec(s.readDB.QueryRowContext(ctx,
		s.q("SELECT "+execSelectAllCols+" FROM agent_sandbox_exec WHERE sandbox_id=? AND exec_id=?"),
		sandboxID, execID), true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// ── Dormant transitions ──

func (s *SQLStore) BeginSuspend(ctx context.Context, sandboxID string, generation int64) (bool, error) {
	now := models.UtcNow()
	res, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route SET status='SUSPENDING', updated_at=?
		WHERE sandbox_id=? AND generation=? AND active_exec_id IS NULL AND status='READY'`),
		now, sandboxID, generation)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		s.invalidateRoute(sandboxID)
		return true, nil
	}
	current, err := s.FindRoute(ctx, sandboxID)
	if err != nil {
		return false, err
	}
	if current == nil || current.Generation != generation {
		return false, errors.New("STALE_SANDBOX_GENERATION")
	}
	switch current.Status {
	case "SUSPENDED":
		return false, nil
	case "SUSPENDING":
		return true, nil
	case "RUNNING":
		return false, errors.New("SANDBOX_SUSPEND_BUSY")
	case "ASSIGNED":
		return false, errors.New("SANDBOX_NOT_READY")
	default:
		return false, errors.New("STALE_SANDBOX_GENERATION")
	}
}

func (s *SQLStore) FinishSuspend(ctx context.Context, sandboxID string, generation int64) error {
	now := models.UtcNow()
	if _, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route
		SET status='SUSPENDED', active_exec_id=NULL, last_active_at=?, updated_at=?
		WHERE sandbox_id=? AND generation=? AND status='SUSPENDING'`),
		now, now, sandboxID, generation); err != nil {
		return err
	}
	s.invalidateRoute(sandboxID)
	current, err := s.FindRoute(ctx, sandboxID)
	if err != nil {
		return err
	}
	if current == nil || current.Generation != generation || current.Status != "SUSPENDED" {
		return errors.New("STALE_SANDBOX_GENERATION")
	}
	return nil
}

func (s *SQLStore) AbortSuspend(ctx context.Context, sandboxID string, generation int64) error {
	now := models.UtcNow()
	_, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route SET status='READY', updated_at=?
		WHERE sandbox_id=? AND generation=? AND status='SUSPENDING'`),
		now, sandboxID, generation)
	if err == nil {
		s.invalidateRoute(sandboxID)
	}
	return err
}

func (s *SQLStore) BeginResume(ctx context.Context, route *models.Route, worker *registry.WorkerInfo, bumpGeneration bool, profileHash, createdBy string) (*models.Route, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := scanRoute(tx.QueryRowContext(ctx,
		s.q("SELECT "+routeSelectCols+" FROM agent_sandbox_route WHERE sandbox_id=? AND generation=? AND status='SUSPENDED'"+s.forUpdate()),
		route.SandboxID, route.Generation))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := models.UtcNow()
	var res sql.Result
	if bumpGeneration {
		ev := models.CompletedLifecycle(current, now, "RESUME_REASSIGNED", "system:route-reassign")
		histRaw, _ := json.Marshal(current.LifecycleHistory)
		newHist := models.BoundedLifecycleHistory(histRaw, &ev, now)
		newHistJSON, _ := json.Marshal(newHist)
		res, err = tx.ExecContext(ctx, s.q(`
			UPDATE agent_sandbox_route
			SET worker_id=?, worker_epoch=?, profile_hash=?, generation=?, status='ASSIGNED',
			    active_exec_id=NULL, last_active_at=?, generation_started_at=?, generation_created_by=?,
			    ready_at=NULL, last_released_generation=?, last_released_at=?, last_release_reason='RESUME_REASSIGNED',
			    last_released_by='system:route-reassign', last_lifetime_ms=?, lifecycle_count=?,
			    total_lifetime_ms=?, lifecycle_history_json=?, updated_at=?
			WHERE sandbox_id=? AND generation=? AND status='SUSPENDED'`),
			worker.WorkerID, worker.WorkerEpoch, profileHash, current.Generation+1, now, now, createdBy,
			current.Generation, now, ev.LifetimeMS, current.LifecycleCount+1,
			current.TotalLifetimeMS+ev.LifetimeMS, string(newHistJSON), now,
			route.SandboxID, route.Generation)
	} else {
		res, err = tx.ExecContext(ctx, s.q(`
			UPDATE agent_sandbox_route
			SET status='ASSIGNED', worker_epoch=?, last_active_at=?, updated_at=?
			WHERE sandbox_id=? AND generation=? AND status='SUSPENDED'`),
			worker.WorkerEpoch, now, now, route.SandboxID, route.Generation)
	}
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.invalidateRoute(route.SandboxID)
	return s.FindRoute(ctx, route.SandboxID)
}

func (s *SQLStore) AbortResume(ctx context.Context, sandboxID string, generation int64) error {
	now := models.UtcNow()
	_, err := s.db.ExecContext(ctx, s.q(`
		UPDATE agent_sandbox_route SET status='SUSPENDED', updated_at=?
		WHERE sandbox_id=? AND generation=? AND status='ASSIGNED'`),
		now, sandboxID, generation)
	if err == nil {
		s.invalidateRoute(sandboxID)
	}
	return err
}

// ── Reaper & Pruning ──

func (s *SQLStore) ListReapableRoutes(ctx context.Context, idleTTL, releasingGrace, runningGrace, limit int) ([]*models.Route, error) {
	now := models.UtcNow()
	idleCutoff := now.Add(-time.Duration(idleTTL) * time.Second)
	relCutoff := now.Add(-time.Duration(releasingGrace) * time.Second)
	runCutoff := now.Add(-time.Duration(runningGrace) * time.Second)
	rows, err := s.db.QueryContext(ctx, s.q(`
		SELECT `+routeSelectCols+` FROM agent_sandbox_route
		WHERE (
			active_exec_id IS NULL AND (
				(status IN ('ASSIGNED', 'READY') AND last_active_at < ?)
				OR (status = 'RELEASING' AND updated_at < ?)
			)
		) OR (
			status = 'RUNNING' AND active_exec_id IS NOT NULL AND last_active_at < ?
		)
		ORDER BY last_active_at ASC LIMIT ?`),
		idleCutoff, relCutoff, runCutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.Route
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQLStore) ListDormantRoutesToReclaim(ctx context.Context, retentionSeconds, suspendingGraceSeconds, limit int) ([]*models.Route, error) {
	now := models.UtcNow()
	suspCutoff := now.Add(-time.Duration(suspendingGraceSeconds) * time.Second)
	var (
		rows *sql.Rows
		err  error
	)
	if retentionSeconds > 0 {
		retCutoff := now.Add(-time.Duration(retentionSeconds) * time.Second)
		rows, err = s.db.QueryContext(ctx, s.q(`
			SELECT `+routeSelectCols+` FROM agent_sandbox_route
			WHERE (status = 'SUSPENDING' AND updated_at < ?)
			   OR (status = 'SUSPENDED' AND last_active_at < ?)
			ORDER BY last_active_at ASC LIMIT ?`),
			suspCutoff, retCutoff, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, s.q(`
			SELECT `+routeSelectCols+` FROM agent_sandbox_route
			WHERE status = 'SUSPENDING' AND updated_at < ?
			ORDER BY last_active_at ASC LIMIT ?`),
			suspCutoff, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.Route
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQLStore) PruneLifecycleHistory(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := models.UtcNow()
	rows, err := tx.QueryContext(ctx, s.q(`
		SELECT sandbox_id, lifecycle_history_json FROM agent_sandbox_route
		WHERE lifecycle_history_json IS NOT NULL ORDER BY updated_at ASC LIMIT 500`+s.forUpdate()))
	if err != nil {
		return 0, err
	}
	type item struct {
		sid string
		raw []byte
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.sid, &it.raw); err != nil {
			_ = rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	_ = rows.Close()
	changed := 0
	for _, it := range items {
		pruned := models.BoundedLifecycleHistory(it.raw, nil, now)
		newRaw, _ := json.Marshal(pruned)
		if string(newRaw) != strings.TrimSpace(string(it.raw)) {
			if _, err := tx.ExecContext(ctx, s.q("UPDATE agent_sandbox_route SET lifecycle_history_json=?, updated_at=? WHERE sandbox_id=?"),
				string(newRaw), now, it.sid); err != nil {
				return 0, err
			}
			changed++
		}
	}
	return changed, tx.Commit()
}

func (s *SQLStore) PruneExecHistory(ctx context.Context, olderThanDays int) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff := models.UtcNow().Add(-time.Duration(olderThanDays) * 24 * time.Hour)
	rows, err := tx.QueryContext(ctx, s.q(`
		SELECT sandbox_id, exec_id FROM agent_sandbox_exec
		WHERE status != 'RUNNING' AND COALESCE(finished_at, started_at) < ?
		ORDER BY started_at LIMIT ?`),
		cutoff, execHistoryBatchMax)
	if err != nil {
		return 0, err
	}
	type key struct{ sid, eid string }
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.sid, &k.eid); err != nil {
			_ = rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	_ = rows.Close()
	if len(keys) == 0 {
		return 0, nil
	}
	deleted := 0
	for _, k := range keys {
		res, err := tx.ExecContext(ctx, s.q("DELETE FROM agent_sandbox_exec WHERE sandbox_id=? AND exec_id=?"), k.sid, k.eid)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		deleted += int(n)
	}
	return deleted, tx.Commit()
}

// ── Fleet Queries ──

func escapeLike(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `%`, `\%`)
	v = strings.ReplaceAll(v, `_`, `\_`)
	return "%" + v + "%"
}

func (s *SQLStore) ListRoutes(ctx context.Context, status, workspaceScopeID, workerID, search string, limit, offset int) ([]*models.Route, int, error) {
	var where []string
	var args []any
	if status != "" {
		where = append(where, "status=?")
		args = append(args, status)
	}
	if workspaceScopeID != "" {
		where = append(where, "workspace_scope_id=?")
		args = append(args, workspaceScopeID)
	}
	if workerID != "" {
		where = append(where, "worker_id=?")
		args = append(args, workerID)
	}
	if search != "" {
		where = append(where, `sandbox_id LIKE ? ESCAPE '\'`)
		args = append(args, escapeLike(search))
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.readDB.QueryRowContext(ctx, s.q("SELECT COUNT(*) FROM agent_sandbox_route"+clause), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.readDB.QueryContext(ctx, s.q("SELECT "+routeSelectCols+" FROM agent_sandbox_route"+clause+" ORDER BY last_active_at DESC LIMIT ? OFFSET ?"), queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*models.Route, 0)
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

func (s *SQLStore) CountRoutesByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT status, COUNT(*) FROM agent_sandbox_route GROUP BY status")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var st string
		var cnt int
		if err := rows.Scan(&st, &cnt); err != nil {
			return nil, err
		}
		out[st] = cnt
	}
	return out, rows.Err()
}

func (s *SQLStore) ListExecs(ctx context.Context, sandboxID, status string, limit, offset int) ([]*models.ExecRecord, int, error) {
	var where []string
	var args []any
	if sandboxID != "" {
		where = append(where, "sandbox_id=?")
		args = append(args, sandboxID)
	}
	if status != "" {
		where = append(where, "status=?")
		args = append(args, status)
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.readDB.QueryRowContext(ctx, s.q("SELECT COUNT(*) FROM agent_sandbox_exec"+clause), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.readDB.QueryContext(ctx, s.q("SELECT "+execSelectMetaCols+" FROM agent_sandbox_exec"+clause+" ORDER BY created_at DESC LIMIT ? OFFSET ?"), queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*models.ExecRecord, 0)
	for rows.Next() {
		rec, err := scanExec(rows, false)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, rec)
	}
	return out, total, rows.Err()
}

func (s *SQLStore) ListWorkers(ctx context.Context) ([]*models.WorkerRow, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT worker_id, worker_epoch, endpoint, status, capacity, running_sessions,
		       profile_hash, heartbeat_at, started_at, updated_at
		FROM agent_sandbox_worker ORDER BY worker_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*models.WorkerRow, 0)
	for rows.Next() {
		var w models.WorkerRow
		var hb, st, upd sql.NullTime
		if err := rows.Scan(&w.WorkerID, &w.WorkerEpoch, &w.Endpoint, &w.Status, &w.Capacity,
			&w.RunningSessions, &w.ProfileHash, &hb, &st, &upd); err != nil {
			return nil, err
		}
		if hb.Valid {
			t := hb.Time.UTC()
			w.HeartbeatAt = &t
		}
		if st.Valid {
			t := st.Time.UTC()
			w.StartedAt = &t
		}
		if upd.Valid {
			t := upd.Time.UTC()
			w.UpdatedAt = &t
		}
		out = append(out, &w)
	}
	return out, rows.Err()
}
