package api

import (
	"net/http"
	"strings"
)

// Import from IIS (docs/api.md 15a): the scan and plan routes. Imports
// from IIS are started with POST /api/imports and kind "iis", and use the
// same /api/imports/{id} actions as Docker's.

func (s *Server) getIIS(w http.ResponseWriter, r *http.Request) error {
	st, err := s.backend.IIS(r.Context())
	if err != nil {
		return err
	}
	if st.Sites == nil {
		st.Sites = []IISSite{}
	}
	if st.PM2 == nil {
		st.PM2 = nz(st.PM2)
	}
	st.Problems = nz(st.Problems)
	writeJSON(w, http.StatusOK, st)
	return nil
}

type iisPlanBody struct {
	Site *string `json:"site"`
}

func (s *Server) iisPlan(w http.ResponseWriter, r *http.Request) error {
	var b iisPlanBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Site == nil || strings.TrimSpace(*b.Site) == "" {
		return ErrInvalidInput("site", "Choose an IIS site.")
	}
	p, err := s.backend.IISPlan(r.Context(), *b.Site)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

// startIISImport is POST /api/imports with kind "iis".
func (s *Server) startIISImport(w http.ResponseWriter, r *http.Request, b importBody) error {
	var fe fieldErrors
	req := IISImportRequest{}
	ids, e := requirementIDs(b.NotNeeded)
	if e != nil {
		return e
	}
	req.NotNeeded = ids
	if b.Site == nil || strings.TrimSpace(*b.Site) == "" {
		fe.add("site", "Choose an IIS site.")
	} else {
		req.Site = *b.Site
	}
	if b.Fingerprint == nil || *b.Fingerprint == "" {
		fe.add("fingerprint", "Review the IIS site first.")
	} else {
		req.Fingerprint = *b.Fingerprint
	}
	if b.Name == nil || !validSiteName(*b.Name) {
		n := ""
		if b.Name != nil {
			n = *b.Name
		}
		fe.add("name", siteNameMessage(n))
	} else {
		req.Name = *b.Name
	}
	if b.ImportEnvFiles != nil {
		req.ImportEnvFiles = *b.ImportEnvFiles
	}
	if b.Domains.Set {
		var ds []string
		if !b.Domains.Null {
			ds = validateDomains(b.Domains.Value, &fe)
		}
		if ds == nil {
			ds = []string{}
		}
		req.Domains = &ds
	}
	if e := fe.err(); e != nil {
		return e
	}
	imp, err := s.backend.StartIISImport(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, imp.normalized())
	return nil
}
