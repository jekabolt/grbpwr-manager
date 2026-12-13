package entity

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	PatternProjectFormatLekaloShirtV1 = "lekalo-shirt-project/1"
	PatternProjectDefaultRevisions    = 50
	PatternProjectMaxRevisions        = 500
	// 48 MiB leaves protobuf framing room under the admin service's 50 MiB receive/send caps.
	PatternProjectMaxPayloadBytes = 48 << 20
)

var (
	ErrPatternProjectConflict         = errors.New("pattern project lock version conflict")
	ErrPatternProjectTechCardNotFound = errors.New("pattern project tech card not found")
)

// PatternProjectConflictError reports the live version so a caller can name the version it must
// reload, rather than returning an unhelpful generic CAS failure.
type PatternProjectConflictError struct {
	LiveVersion uint64
}

func (e *PatternProjectConflictError) Error() string {
	return fmt.Sprintf("%s: live lock_version is %d", ErrPatternProjectConflict, e.LiveVersion)
}

func (e *PatternProjectConflictError) Is(target error) bool {
	return target == ErrPatternProjectConflict
}

// PatternProject is the searchable current row. PayloadObjectKey is an internal private-object
// reference and must never be exposed on the admin API.
type PatternProject struct {
	ID               string         `db:"id"`
	Title            string         `db:"title"`
	TechCardID       sql.NullInt64  `db:"tech_card_id"`
	Format           string         `db:"format"`
	PayloadObjectKey string         `db:"payload_object_key"`
	PayloadSHA256    string         `db:"payload_sha256"`
	PayloadSize      uint64         `db:"payload_size"`
	CurrentRevision  uint32         `db:"current_revision"`
	LockVersion      uint64         `db:"lock_version"`
	CreatedBy        string         `db:"created_by"`
	CreatedAt        time.Time      `db:"created_at"`
	UpdatedBy        string         `db:"updated_by"`
	UpdatedAt        time.Time      `db:"updated_at"`
	DeletedBy        sql.NullString `db:"deleted_by"`
	DeletedAt        sql.NullTime   `db:"deleted_at"`
}

type PatternProjectRevision struct {
	ProjectID        string    `db:"project_id"`
	Revision         uint32    `db:"revision"`
	PayloadObjectKey string    `db:"payload_object_key"`
	PayloadSHA256    string    `db:"payload_sha256"`
	PayloadSize      uint64    `db:"payload_size"`
	Author           string    `db:"author"`
	CreatedAt        time.Time `db:"created_at"`
}

type PatternProjectDocument struct {
	Project  PatternProject
	Revision PatternProjectRevision
}

// PatternProjectSave is metadata for bytes already placed in private object storage. The store
// owns the CAS and revision transaction; the service owns byte validation and orphan cleanup.
type PatternProjectSave struct {
	ID                  string
	Title               string
	TechCardID          sql.NullInt64
	Format              string
	PayloadObjectKey    string
	PayloadSHA256       string
	PayloadSize         uint64
	ExpectedLockVersion uint64
	Actor               string
}
