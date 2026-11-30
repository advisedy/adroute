package adroute

import (
	"context"
	"net/http"
)

// WebUpdater is optional. The HTTP layer never chooses a download location,
// executable path, or command based on client-provided input.
type WebUpdater interface {
	Status() UpdateStatus
	Check(context.Context) (UpdateStatus, error)
	Install(string) (UpdateStatus, error)
}

type UpdateStatus struct {
	Current string `json:"current"`
	Latest  string `json:"latest,omitempty"`
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
}

func (a *HTTPApp) updateAPI(w http.ResponseWriter, r *http.Request) bool {
	u := a.opts.Updater
	if u == nil {
		return false
	}
	var result UpdateStatus
	var err error
	status := http.StatusOK
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/update":
		result = u.Status()
	case r.Method == http.MethodPost && r.URL.Path == "/api/update/check":
		result, err = u.Check(r.Context())
	case r.Method == http.MethodPost && r.URL.Path == "/api/update/install":
		var request struct {
			Version string `json:"version"`
		}
		body, e := decodeBody(r, 1024)
		if e != nil {
			a.fail(w, e)
			return true
		}
		if e = strictManagementJSON(body, &request); e != nil {
			a.fail(w, e)
			return true
		}
		result, err = u.Install(request.Version)
		status = http.StatusAccepted
	default:
		return false
	}
	if err != nil {
		a.fail(w, err)
	} else {
		a.json(w, status, result)
	}
	return true
}
