package postgres

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"idp-cmi/internal/cmi"
)

// Reports on a source (KB5, ADR-0001 D81). A member who can read a document may report that it is wrong; the owner of the document, the
// managers of its base and the administrators see the reports and mark them resolved. A report lives only here.

// MaxReportsPerHour is how many reports one reporter may write in an hour.
const MaxReportsPerHour = 20

// reportReadable is the visibility of a document as the member routes decide it (D7, D23, D53): the caller's ceiling and ACL, the
// excluded sources, and the bases of the caller's scope. Placeholders $1 subject, $2 roles, $3 ceiling rank, $4 excluded sources.
const reportReadable = `(TRUE` + aclSQL + kbScopeSQL + `)`

// reportHandler is who may handle a report on the document d of base kb: an administrator (not for another member's personal base,
// which stays that member's: D53), or - when they can read the document - the person it names as its owner or a manager of its base.
// $5 is whether the caller is an administrator.
func reportHandlerSQL() string {
	return `(($5 AND (kb.scope_kind <> 'subject' OR kb.scope_id = $1)) OR (` + reportReadable + excludeSQL("$4") + ` AND (d.owner = $1 OR (kb.scope_kind = 'subject' AND kb.scope_id = $1) OR (kb.scope_kind <> 'subject' AND ($1 = ANY(kb.manager_subjects) OR kb.manager_roles && $2::text[])))))`
}

const reportFrom = ` FROM knowledge_reports r JOIN knowledge_documents d ON d.id = r.document_id JOIN knowledge_bases kb ON kb.id = r.knowledge_base_id
	JOIN sources s ON s.id = d.source_id, LATERAL (SELECT d.status, d.valid_until, d.sensitivity, d.acl_subjects, d.acl_roles) x`

const reportCols = `r.id::text, r.document_id::text, d.uri, d.title, r.where_text, r.text, r.reported_by, r.reported_at, r.status, coalesce(r.resolved_by, ''), r.resolved_at, r.note`

func scanReport(row pgx.Row) (*cmi.Report, error) {
	var r cmi.Report
	var resolvedAt *time.Time
	if err := row.Scan(&r.ID, &r.DocumentID, &r.URI, &r.Title, &r.Where, &r.Text, &r.ReportedBy, &r.ReportedAt, &r.Status, &r.ResolvedBy, &resolvedAt, &r.Note); err != nil {
		return nil, err
	}
	if resolvedAt != nil {
		r.ResolvedAt = *resolvedAt
	}
	return &r, nil
}

func reportArgs(v Visibility) []any {
	return []any{v.Subject, rolesOrEmpty(v.Roles), rank(v.Ceiling), excluded(v), isAdmin(v.Roles)}
}

// CreateReport records the report of a member on a document the member can read (the predicate of GetMemberDocument); a document the
// member cannot read is not found. The audit names the document, never the words.
func (s *Store) CreateReport(ctx context.Context, tenant, docID string, v Visibility, where, text string) (string, error) {
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > cmi.MaxReportText {
		return "", fail("INVALID", "text is required (at most %d characters)", cmi.MaxReportText)
	}
	if utf8.RuneCountInString(where) > cmi.MaxReportWhere {
		return "", fail("INVALID", "where is at most %d characters", cmi.MaxReportWhere)
	}
	if !IsUUID(docID) {
		return "", fail("NOT_FOUND", "document not found")
	}
	id := NewUUID()
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, v); err != nil {
			return err
		}
		// a reporter writes at most so many reports an hour: a page that lets everyone write to the inbox of a document's owner is a way to flood it
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_reports WHERE reported_by = $1 AND reported_at > now() - interval '1 hour'`, v.Subject).Scan(&recent); err != nil {
			return err
		}
		if recent >= MaxReportsPerHour {
			return fail("RATE_LIMITED", "at most %d reports an hour", MaxReportsPerHour)
		}
		var baseID string
		err := tx.QueryRow(ctx, `SELECT d.knowledge_base_id::text FROM knowledge_documents d JOIN sources s ON s.id = d.source_id, LATERAL (SELECT d.status, d.valid_until, d.sensitivity, d.acl_subjects, d.acl_roles) x
			WHERE d.id = $5`+memberDocSQL(v, true), v.Subject, rolesOrEmpty(v.Roles), rank(v.Ceiling), excluded(v), docID).Scan(&baseID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "document not found")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_reports (id, tenant_id, document_id, knowledge_base_id, where_text, text, reported_by) VALUES ($1, current_tenant(), $2, $3, $4, $5, $6)`,
			id, docID, baseID, where, text, v.Subject); err != nil {
			return err
		}
		return Audit(ctx, tx, tenant, v.Subject, "knowledge.report.create", id, map[string]any{"documentId": docID, "base": baseID})
	})
	return id, err
}

// ReportQuery selects reports. Status is open, resolved or empty (both); AssignedToMe keeps the reports on documents the caller is the owner of.
type ReportQuery struct {
	Status        string
	KnowledgeBase string
	AssignedToMe  bool
	Limit         int
}

// ListReports returns the reports the caller may see, newest first: the ones they wrote, and - for a document they can read - those on
// documents they own or whose base they manage; an administrator sees all but those of another member's personal base.
func (s *Store) ListReports(ctx context.Context, tenant string, v Visibility, q ReportQuery) ([]cmi.Report, error) {
	if q.Status != "" && q.Status != cmi.ReportOpen && q.Status != cmi.ReportResolved {
		return nil, fail("INVALID", "status is open or resolved")
	}
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	out := []cmi.Report{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, Visibility{Subject: v.Subject, Roles: v.Roles}); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+reportCols+reportFrom+`
			WHERE d.erasure_id IS NULL AND (r.reported_by = $1 OR `+reportHandlerSQL()+`)
			  AND ($6 = '' OR r.status = $6) AND ($7 = '' OR kb.name = $7) AND (NOT $8 OR d.owner = $1)
			ORDER BY r.reported_at DESC, r.id LIMIT $9`, append(reportArgs(v), q.Status, q.KnowledgeBase, q.AssignedToMe, q.Limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanReport(rows)
			if err != nil {
				return err
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	return out, err
}

// ResolveReport marks a report resolved. A report the caller cannot see is not found; one they see but may not handle (their own, as a
// plain reporter) is forbidden; one already resolved is a conflict.
func (s *Store) ResolveReport(ctx context.Context, tenant, id string, v Visibility, note string) (*cmi.Report, error) {
	if utf8.RuneCountInString(note) > cmi.MaxReportNote {
		return nil, fail("INVALID", "note is at most %d characters", cmi.MaxReportNote)
	}
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "report not found")
	}
	var out *cmi.Report
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := bindView(ctx, tx, Visibility{Subject: v.Subject, Roles: v.Roles}); err != nil {
			return err
		}
		var can bool
		var status string
		err := tx.QueryRow(ctx, `SELECT `+reportHandlerSQL()+`, r.status`+reportFrom+`
			WHERE r.id = $6 AND d.erasure_id IS NULL AND (r.reported_by = $1 OR `+reportHandlerSQL()+`) FOR UPDATE OF r`, append(reportArgs(v), id)...).Scan(&can, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "report not found")
		}
		if err != nil {
			return err
		}
		if !can {
			return fail("FORBIDDEN", "only the owner of the document, a manager of its base or an administrator resolves a report")
		}
		if status == cmi.ReportResolved {
			return fail("CONFLICT", "the report is resolved already")
		}
		if _, err := tx.Exec(ctx, `UPDATE knowledge_reports SET status = 'resolved', resolved_by = $2, resolved_at = now(), note = $3 WHERE id = $1`, id, v.Subject, note); err != nil {
			return err
		}
		if err := Audit(ctx, tx, tenant, v.Subject, "knowledge.report.resolve", id, nil); err != nil {
			return err
		}
		out, err = scanReport(tx.QueryRow(ctx, `SELECT `+reportCols+reportFrom+` WHERE r.id = $1`, id))
		return err
	})
	return out, err
}
