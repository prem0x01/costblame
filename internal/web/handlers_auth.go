package web

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/auth"
)

const maxFormBytes = 64 << 10

// notices are the confirmation messages a redirect can ask the next page to show.
// They are looked up by code, never echoed from the query string, so a crafted
// link cannot put its own text on the page.
var notices = map[string]string{
	"password":       "Password changed. Your other sessions were signed out.",
	"created":        "User created.",
	"updated":        "User updated.",
	"reset":          "Password reset. The user was signed out everywhere.",
	"revoked":        "Session signed out.",
	"revoked-others": "Your other sessions were signed out.",
}

func (h *Handler) registerAuth(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", h.LoginPage)
	mux.HandleFunc("POST /login", h.LoginSubmit)
	mux.HandleFunc("POST /logout", h.Logout)
	mux.HandleFunc("GET /setup-admin", h.SetupAdminPage)
	mux.HandleFunc("POST /setup-admin", h.SetupAdminSubmit)

	mux.HandleFunc("GET /account", h.AccountPage)
	mux.HandleFunc("POST /account/password", h.AccountPassword)
	mux.HandleFunc("POST /account/sessions/revoke-others", h.AccountRevokeOthers)
	mux.HandleFunc("POST /account/sessions/{id}/revoke", h.AccountRevoke)

	mux.HandleFunc("GET /admin/users", h.UsersPage)
	mux.HandleFunc("POST /admin/users", h.UserCreate)
	mux.HandleFunc("POST /admin/users/{id}/role", h.UserRole)
	mux.HandleFunc("POST /admin/users/{id}/status", h.UserStatus)
	mux.HandleFunc("POST /admin/users/{id}/password", h.UserResetPassword)
	mux.HandleFunc("GET /admin/audit", h.AuditPage)
}

// ---- sign in ----

type authPage struct {
	pageBase
	Error       string
	Next        string
	Username    string
	DisplayName string
}

func (h *Handler) formValues(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

// LoginPage handles GET /login.
func (h *Handler) LoginPage(w http.ResponseWriter, r *http.Request) {
	if needs, _ := h.auth.NeedsSetup(r.Context()); needs {
		http.Redirect(w, r, "/setup-admin", http.StatusSeeOther)
		return
	}
	next := auth.SafeNext(r.URL.Query().Get("next"))
	// Already signed in: go where the user was headed.
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		if _, err := h.auth.Authenticate(r.Context(), c.Value); err == nil {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
	}
	h.templates.renderPageStatus(w, http.StatusOK, "auth_login.html", authPage{Next: next})
}

// LoginSubmit handles POST /login.
func (h *Handler) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !h.formValues(w, r) {
		return
	}
	username, next := r.PostFormValue("username"), auth.SafeNext(r.PostFormValue("next"))
	token, _, err := h.auth.Login(r.Context(), username, r.PostFormValue("password"), auth.ClientIP(r), r.UserAgent())
	switch {
	case err == nil:
		http.SetCookie(w, auth.NewSessionCookie(token, h.auth.Config().SessionTTL, auth.CookieSecure(r, h.secure)))
		http.Redirect(w, r, next, http.StatusSeeOther)
	case errors.Is(err, auth.ErrThrottled):
		w.Header().Set("Retry-After", "900")
		h.templates.renderPageStatus(w, http.StatusTooManyRequests, "auth_login.html", authPage{
			Error: "Too many failed attempts. Wait about 15 minutes and try again.", Next: next, Username: username})
	case errors.Is(err, auth.ErrInvalidCredentials):
		h.templates.renderPageStatus(w, http.StatusUnauthorized, "auth_login.html", authPage{
			Error: "Invalid username or password.", Next: next, Username: username})
	default:
		slog.Error("web: login", "err", err)
		h.templates.renderPageStatus(w, http.StatusInternalServerError, "auth_login.html", authPage{
			Error: "Something went wrong. Try again.", Next: next, Username: username})
	}
}

// Logout handles POST /logout.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	h.auth.Logout(r.Context(), auth.FromContext(r.Context()), auth.ClientIP(r))
	http.SetCookie(w, auth.ClearedSessionCookie(auth.CookieSecure(r, h.secure)))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- first-run setup ----

// SetupAdminPage handles GET /setup-admin. It exists only while no user does.
func (h *Handler) SetupAdminPage(w http.ResponseWriter, r *http.Request) {
	if needs, _ := h.auth.NeedsSetup(r.Context()); !needs {
		http.NotFound(w, r)
		return
	}
	h.templates.renderPageStatus(w, http.StatusOK, "auth_setup.html", authPage{})
}

// SetupAdminSubmit handles POST /setup-admin.
func (h *Handler) SetupAdminSubmit(w http.ResponseWriter, r *http.Request) {
	if !h.formValues(w, r) {
		return
	}
	username, display := r.PostFormValue("username"), r.PostFormValue("display_name")
	page := func(status int, msg string) {
		h.templates.renderPageStatus(w, status, "auth_setup.html", authPage{Error: msg, Username: username, DisplayName: display})
	}
	password := r.PostFormValue("password")
	if password != r.PostFormValue("confirm") {
		page(http.StatusBadRequest, "The two passwords do not match.")
		return
	}

	ip := auth.ClientIP(r)
	_, err := h.auth.Bootstrap(r.Context(), r.PostFormValue("setup_token"), username, display, password, ip)
	var verr *auth.ValidationError
	switch {
	case err == nil:
	case errors.Is(err, auth.ErrSetupDone):
		http.NotFound(w, r)
		return
	case errors.Is(err, auth.ErrThrottled):
		w.Header().Set("Retry-After", "900")
		page(http.StatusTooManyRequests, "Too many attempts. Wait about 15 minutes and try again.")
		return
	case errors.Is(err, auth.ErrBadBootstrapToken):
		page(http.StatusForbidden, "That setup token is not correct. It is printed in the server's log when it starts.")
		return
	case errors.As(err, &verr):
		page(http.StatusBadRequest, verr.Msg)
		return
	default:
		slog.Error("web: first-run setup", "err", err)
		page(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}

	// Sign the new administrator straight in.
	token, _, err := h.auth.Login(r.Context(), username, password, ip, r.UserAgent())
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, auth.NewSessionCookie(token, h.auth.Config().SessionTTL, auth.CookieSecure(r, h.secure)))
	// The new administrator's next job is connecting costblame to their cloud.
	dest := "/"
	if h.setup != nil {
		dest = "/setup"
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// ---- account ----

type sessionRow struct {
	auth.Session
	Current bool
}

type accountPage struct {
	pageBase
	Error    string
	Notice   string
	Sessions []sessionRow
}

func (h *Handler) accountData(r *http.Request, errMsg string) (accountPage, error) {
	id := auth.FromContext(r.Context())
	sessions, err := h.auth.Sessions(r.Context(), id.User.ID)
	if err != nil {
		return accountPage{}, err
	}
	rows := make([]sessionRow, len(sessions))
	for i, s := range sessions {
		rows[i] = sessionRow{Session: s, Current: s.ID == id.SessionID}
	}
	return accountPage{pageBase: h.base(r, "account"), Error: errMsg, Notice: notices[r.URL.Query().Get("ok")], Sessions: rows}, nil
}

func (h *Handler) renderAccount(w http.ResponseWriter, r *http.Request, status int, errMsg string) {
	data, err := h.accountData(r, errMsg)
	if err != nil {
		slog.Error("web: account page", "err", err)
		http.Error(w, "could not load your account", http.StatusInternalServerError)
		return
	}
	h.templates.renderPageStatus(w, status, "account.html", data)
}

// AccountPage handles GET /account.
func (h *Handler) AccountPage(w http.ResponseWriter, r *http.Request) {
	h.renderAccount(w, r, http.StatusOK, "")
}

// AccountPassword handles POST /account/password.
func (h *Handler) AccountPassword(w http.ResponseWriter, r *http.Request) {
	if !h.formValues(w, r) {
		return
	}
	if r.PostFormValue("new_password") != r.PostFormValue("confirm") {
		h.renderAccount(w, r, http.StatusBadRequest, "The two new passwords do not match.")
		return
	}
	err := h.auth.ChangePassword(r.Context(), auth.FromContext(r.Context()), r.PostFormValue("current_password"), r.PostFormValue("new_password"), auth.ClientIP(r))
	var verr *auth.ValidationError
	switch {
	case err == nil:
		http.Redirect(w, r, "/account?ok=password", http.StatusSeeOther)
	case errors.Is(err, auth.ErrThrottled):
		h.renderAccount(w, r, http.StatusTooManyRequests, "Too many wrong attempts. Try again later.")
	case errors.As(err, &verr):
		h.renderAccount(w, r, http.StatusBadRequest, verr.Msg)
	default:
		slog.Error("web: change password", "err", err)
		h.renderAccount(w, r, http.StatusInternalServerError, "Something went wrong. Try again.")
	}
}

// AccountRevoke handles POST /account/sessions/{id}/revoke.
func (h *Handler) AccountRevoke(w http.ResponseWriter, r *http.Request) {
	err := h.auth.RevokeSession(r.Context(), auth.FromContext(r.Context()), r.PathValue("id"), auth.ClientIP(r))
	if err != nil && !errors.Is(err, auth.ErrSessionNotFound) {
		slog.Error("web: revoke session", "err", err)
		http.Error(w, "could not sign that session out", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/account?ok=revoked", http.StatusSeeOther)
}

// AccountRevokeOthers handles POST /account/sessions/revoke-others.
func (h *Handler) AccountRevokeOthers(w http.ResponseWriter, r *http.Request) {
	if _, err := h.auth.RevokeOtherSessions(r.Context(), auth.FromContext(r.Context()), auth.ClientIP(r)); err != nil {
		slog.Error("web: revoke other sessions", "err", err)
		http.Error(w, "could not sign out your other sessions", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/account?ok=revoked-others", http.StatusSeeOther)
}

// ---- administration ----

type userRow struct {
	auth.User
	Self bool
}

type usersPage struct {
	pageBase
	Error    string
	Notice   string
	Users    []userRow
	Username string // re-filled when creating a user failed
	Display  string
}

func (h *Handler) renderUsers(w http.ResponseWriter, r *http.Request, status int, errMsg, username, display string) {
	id := auth.FromContext(r.Context())
	users, err := h.auth.ListUsers(r.Context(), id)
	if err != nil {
		slog.Error("web: list users", "err", err)
		http.Error(w, "could not load users", http.StatusInternalServerError)
		return
	}
	rows := make([]userRow, len(users))
	for i, u := range users {
		rows[i] = userRow{User: u, Self: u.ID == id.User.ID}
	}
	h.templates.renderPageStatus(w, status, "admin_users.html", usersPage{
		pageBase: h.base(r, "users"), Error: errMsg, Notice: notices[r.URL.Query().Get("ok")], Users: rows, Username: username, Display: display})
}

func (h *Handler) adminOnly(w http.ResponseWriter, r *http.Request) bool {
	if !auth.FromContext(r.Context()).IsAdmin() { // the gate already checks; this is a second lock
		http.Error(w, "administrators only", http.StatusForbidden)
		return false
	}
	return true
}

// UsersPage handles GET /admin/users.
func (h *Handler) UsersPage(w http.ResponseWriter, r *http.Request) {
	if h.adminOnly(w, r) {
		h.renderUsers(w, r, http.StatusOK, "", "", "")
	}
}

// failUsers re-shows the users page for a failed action.
func (h *Handler) failUsers(w http.ResponseWriter, r *http.Request, err error, username, display string) {
	var verr *auth.ValidationError
	switch {
	case errors.As(err, &verr):
		h.renderUsers(w, r, http.StatusBadRequest, verr.Msg, username, display)
	case errors.Is(err, auth.ErrUserNotFound):
		h.renderUsers(w, r, http.StatusNotFound, "That user no longer exists.", username, display)
	default:
		slog.Error("web: user administration", "err", err)
		h.renderUsers(w, r, http.StatusInternalServerError, "Something went wrong. Try again.", username, display)
	}
}

// UserCreate handles POST /admin/users.
func (h *Handler) UserCreate(w http.ResponseWriter, r *http.Request) {
	if !h.adminOnly(w, r) || !h.formValues(w, r) {
		return
	}
	username, display := r.PostFormValue("username"), r.PostFormValue("display_name")
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		h.renderUsers(w, r, http.StatusBadRequest, "The two passwords do not match.", username, display)
		return
	}
	_, err := h.auth.CreateUser(r.Context(), auth.FromContext(r.Context()), username, display,
		auth.Role(r.PostFormValue("role")), r.PostFormValue("password"), auth.ClientIP(r))
	if err != nil {
		h.failUsers(w, r, err, username, display)
		return
	}
	http.Redirect(w, r, "/admin/users?ok=created", http.StatusSeeOther)
}

// UserRole handles POST /admin/users/{id}/role.
func (h *Handler) UserRole(w http.ResponseWriter, r *http.Request) {
	if !h.adminOnly(w, r) || !h.formValues(w, r) {
		return
	}
	role := auth.Role(r.PostFormValue("role"))
	h.updateUser(w, r, auth.UserUpdate{Role: &role})
}

// UserStatus handles POST /admin/users/{id}/status (disabled=1 or 0).
func (h *Handler) UserStatus(w http.ResponseWriter, r *http.Request) {
	if !h.adminOnly(w, r) || !h.formValues(w, r) {
		return
	}
	disabled := r.PostFormValue("disabled") == "1"
	h.updateUser(w, r, auth.UserUpdate{Disabled: &disabled})
}

func (h *Handler) updateUser(w http.ResponseWriter, r *http.Request, upd auth.UserUpdate) {
	if _, err := uuid.Parse(r.PathValue("id")); err != nil {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	if err := h.auth.UpdateUser(r.Context(), auth.FromContext(r.Context()), r.PathValue("id"), upd, auth.ClientIP(r)); err != nil {
		h.failUsers(w, r, err, "", "")
		return
	}
	http.Redirect(w, r, "/admin/users?ok=updated", http.StatusSeeOther)
}

// UserResetPassword handles POST /admin/users/{id}/password.
func (h *Handler) UserResetPassword(w http.ResponseWriter, r *http.Request) {
	if !h.adminOnly(w, r) || !h.formValues(w, r) {
		return
	}
	if _, err := uuid.Parse(r.PathValue("id")); err != nil {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	if err := h.auth.ResetPassword(r.Context(), auth.FromContext(r.Context()), r.PathValue("id"), r.PostFormValue("new_password"), auth.ClientIP(r)); err != nil {
		h.failUsers(w, r, err, "", "")
		return
	}
	http.Redirect(w, r, "/admin/users?ok=reset", http.StatusSeeOther)
}

type auditPage struct {
	pageBase
	Events   []auth.AuditEvent
	Total    int
	Page     int
	Pages    int
	HasPrev  bool
	HasNext  bool
	PrevPage int
	NextPage int
}

const auditPageSize = 50

// AuditPage handles GET /admin/audit?page=N.
func (h *Handler) AuditPage(w http.ResponseWriter, r *http.Request) {
	if !h.adminOnly(w, r) {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	events, total, err := h.auth.AuditLog(r.Context(), auth.FromContext(r.Context()), auditPageSize, (page-1)*auditPageSize)
	if err != nil {
		slog.Error("web: audit log", "err", err)
		http.Error(w, "could not load the audit log", http.StatusInternalServerError)
		return
	}
	pages := (total + auditPageSize - 1) / auditPageSize
	if pages == 0 {
		pages = 1
	}
	h.templates.renderPageStatus(w, http.StatusOK, "admin_audit.html", auditPage{
		pageBase: h.base(r, "audit"), Events: events, Total: total, Page: page, Pages: pages,
		HasPrev: page > 1, HasNext: page < pages, PrevPage: page - 1, NextPage: page + 1,
	})
}
