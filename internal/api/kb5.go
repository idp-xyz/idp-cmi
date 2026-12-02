package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/cmi"
	"idp-cmi/internal/pdp"
	"idp-cmi/internal/transport"
)

// The routes of KB5 (ADR-0001 D81): reports on a source, the import of an archive, the outline of a document.

// docFilter reads reviewOverdue and owner from a list request.
func docFilter(r *http.Request) (postgres.DocFilter, error) {
	var f postgres.DocFilter
	switch v := r.URL.Query().Get("reviewOverdue"); v {
	case "", "false":
	case "true":
		f.ReviewOverdue = true
	default:
		return f, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "reviewOverdue is true or false")
	}
	switch v := r.URL.Query().Get("owner"); v {
	case "":
	case "me":
		f.OwnerMe = true
	default:
		return f, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "owner is me")
	}
	return f, nil
}

// memberDocFilter is docFilter plus the filters of the member list: knowledgeBase (me or a name), status and docType.
func memberDocFilter(r *http.Request) (postgres.DocFilter, error) {
	f, err := docFilter(r)
	if err != nil {
		return f, err
	}
	q := r.URL.Query()
	f.KnowledgeBase, f.Status, f.DocType = q.Get("knowledgeBase"), q.Get("status"), q.Get("docType")
	if f.KnowledgeBase != "" && f.KnowledgeBase != cmi.PersonalAlias && !cmi.ValidName(f.KnowledgeBase) {
		return f, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "knowledgeBase is me or the name of a knowledge base")
	}
	switch f.Status {
	case "", cmi.StatusActive, cmi.StatusSuperseded, cmi.StatusRevoked, cmi.StatusExpired, cmi.DocumentPending, cmi.DocumentDuplicate:
	default:
		return f, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "status is active, superseded, revoked, expired, pending or duplicate")
	}
	if f.DocType != "" && !cmi.ValidName(f.DocType) {
		return f, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "docType is a document type name")
	}
	return f, nil
}

// importFields are the default metadata of an import by the name each has as a query parameter, a form field and (with the prefix Idp-) a header.
var importFields = map[string]string{"docType": "Idp-Doc-Type", "validFrom": "Idp-Valid-From", "owner": "Idp-Owner", "reviewDue": "Idp-Review-Due", "entities": "Idp-Entities", "sensitivity": "Idp-Sensitivity"}

// importDefaults reads the defaults: a query parameter wins over a header, a header over a form field.
func importDefaults(r *http.Request, form map[string]string) (postgres.ImportDefaults, error) {
	get := func(name string) string {
		if v := r.URL.Query().Get(name); v != "" {
			return v
		}
		if v := r.Header.Get(importFields[name]); v != "" {
			return v
		}
		return form[name]
	}
	var d postgres.ImportDefaults
	d.DocType, d.Owner, d.Sensitivity = get("docType"), get("owner"), get("sensitivity")
	for name, dst := range map[string]*time.Time{"validFrom": &d.ValidFrom, "reviewDue": &d.ReviewDue} {
		if v := get(name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return d, transport.Fail(http.StatusUnprocessableEntity, "INVALID", name+" is a date and time in RFC 3339")
			}
			*dst = t
		}
	}
	if v := get("entities"); v != "" {
		if err := json.Unmarshal([]byte(v), &d.Entities); err != nil {
			return d, transport.Fail(http.StatusUnprocessableEntity, "INVALID", `entities is a JSON array of {"type", "id"}`)
		}
	}
	return d, nil
}

// readArchive reads the zip of an import request: the body itself, or the part named file of a multipart body (the form fields that come
// before it are the defaults). It reads at most the limit.
func readArchive(r *http.Request) ([]byte, map[string]string, error) {
	limit := int64(postgres.ImportZipLimit)
	body := http.MaxBytesReader(nil, r.Body, limit+1)
	form := map[string]string{}
	mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var src io.Reader = body
	if mt == "multipart/form-data" {
		mr := multipart.NewReader(body, params["boundary"])
		found := false
		for !found {
			part, err := mr.NextPart()
			if err != nil {
				return nil, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "the form has no file part")
			}
			if part.FormName() == "file" {
				src, found = part, true
				break
			}
			if _, ok := importFields[part.FormName()]; ok {
				b, _ := io.ReadAll(io.LimitReader(part, 64<<10))
				form[part.FormName()] = string(b)
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil {
		return nil, nil, transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "body unreadable: "+err.Error())
	}
	if int64(len(data)) > limit {
		return nil, nil, transport.Fail(http.StatusRequestEntityTooLarge, "TOO_LARGE", "the archive is larger than "+strconv.FormatInt(limit>>20, 10)+" MiB")
	}
	return data, form, nil
}

func (a *API) kb5Routes(mux *http.ServeMux) {
	admin, writer, reader := authorization.RoleAdmin, authorization.RoleWriter, authorization.RoleReader

	// ---- the bases the caller can see, with what they may do (a member route; the administrators' is /api/v1/knowledge/bases) ----
	mux.Handle("GET /v1/knowledge/bases", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.ListMemberBases(r.Context(), p.Tenant, v)
		return 200, map[string]any{"knowledgeBases": out}, err
	}, admin, reader, writer))

	// ---- reports ----
	mux.Handle("POST /v1/knowledge/documents/{id}/reports", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Where string `json:"where"`
			Text  string `json:"text"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")})
		if err != nil {
			return 0, nil, err
		}
		id, err := a.Store.CreateReport(r.Context(), p.Tenant, r.PathValue("id"), v, in.Where, in.Text)
		return http.StatusCreated, map[string]any{"reportId": id}, err
	}, admin, reader, writer))
	mux.Handle("GET /v1/knowledge/reports", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge"})
		if err != nil {
			return 0, nil, err
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		mine := false
		switch q.Get("assignedToMe") {
		case "", "false":
		case "true":
			mine = true
		default:
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "assignedToMe is true or false")
		}
		out, err := a.Store.ListReports(r.Context(), p.Tenant, v, postgres.ReportQuery{Status: q.Get("status"), KnowledgeBase: q.Get("knowledgeBase"), AssignedToMe: mine, Limit: limit})
		return 200, map[string]any{"reports": out}, err
	}, admin, reader, writer))
	mux.Handle("POST /v1/knowledge/reports/{id}/resolve", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Note string `json:"note"`
		}
		if r.ContentLength != 0 {
			if err := decode(r, &in); err != nil {
				return 0, nil, err
			}
		}
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge"})
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.ResolveReport(r.Context(), p.Tenant, r.PathValue("id"), v, in.Note)
		return 200, out, err
	}, admin, reader, writer))

	// ---- the outline of a document ----
	// The version is found under the visibility of read, the PDP is asked about that version, and a denial is the same 404 as a
	// document that is not there; another member's personal base is outlined only by naming the member (subject), as it is read.
	mux.Handle("GET /v1/knowledge/documents/{id}/outline", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		id := r.PathValue("id")
		if !postgres.IsUUID(id) {
			return 0, nil, transport.Fail(http.StatusNotFound, "NOT_FOUND", "document not found")
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		var scope *cmi.Scope
		if sub := r.URL.Query().Get("subject"); sub != "" {
			scope = &cmi.Scope{Kind: cmi.ScopeSubject, ID: sub}
		}
		t, err := a.Resolver.TargetOf(r.Context(), p.Tenant, v, id, "", nil, scope, nil)
		if err != nil {
			return 0, nil, requestError(err)
		}
		o, err := a.authorize(r, p, "knowledge.read", pdp.Resource{Kind: "knowledge", ID: t.ID, Source: t.Source, Sensitivity: t.Sensitivity}, "")
		if err != nil {
			var pb *transport.Problem
			if errors.As(err, &pb) && pb.Code == "PDP_DENIED" {
				return 0, nil, transport.Fail(http.StatusNotFound, "NOT_FOUND", "document not found")
			}
			return 0, nil, err
		}
		out, err := a.Resolver.Outline(r.Context(), p.Tenant, narrow(v, o), t.ID, t.ID, scope)
		if err != nil {
			return 0, nil, requestError(err)
		}
		return 200, out, nil
	}, admin, reader, writer))

	// ---- the import of an archive ----
	mux.Handle("POST /v1/knowledge/imports", a.transferDeadline(a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		base := r.URL.Query().Get("knowledgeBase")
		if base == "" {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "knowledgeBase is required: a knowledge base name, or me")
		}
		prefix, err := postgres.CleanImportPrefix(r.URL.Query().Get("pathPrefix"))
		if err != nil {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
		}
		// order as for an original (D54): who the caller is and what the PDP says, the right to write the base, and only then the body
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge"}, "knowledge.write")
		if err != nil {
			return 0, nil, err
		}
		if err := a.Store.CheckImport(r.Context(), p.Tenant, v, base); err != nil {
			return 0, nil, err
		}
		release, ok := a.uploads.acquire(p.Tenant+"/"+p.Subject, MaxConcurrentUploads)
		if !ok {
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many uploads are in progress for this caller; wait for one to finish")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		defer release()
		maxBytes := a.MaxUploadBytesInFlight
		if maxBytes <= 0 {
			maxBytes = DefaultUploadBytesInFlight
		}
		reserve := int64(postgres.ImportZipLimit)
		if r.ContentLength > reserve {
			return 0, nil, transport.Fail(http.StatusRequestEntityTooLarge, "TOO_LARGE", "the archive is larger than the limit")
		} else if r.ContentLength >= 0 {
			reserve = max(r.ContentLength, 1)
		}
		releaseBytes, ok := a.upBytes.acquire(min(reserve, maxBytes), maxBytes)
		if !ok {
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many archives are being received at once; try again in a moment")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		defer releaseBytes()
		data, form, err := readArchive(r)
		if err != nil {
			return 0, nil, err
		}
		def, err := importDefaults(r, form)
		if err != nil {
			return 0, nil, err
		}
		id, err := a.Store.CreateImport(r.Context(), p.Tenant, v, base, prefix, def, data)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusAccepted, map[string]any{"importId": id}, nil
	}, admin, reader, writer)))
	mux.Handle("GET /v1/knowledge/imports/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.GetImport(r.Context(), p.Tenant, r.PathValue("id"), v)
		return 200, out, err
	}, admin, reader, writer))
}
