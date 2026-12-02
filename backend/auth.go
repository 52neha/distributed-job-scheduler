package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sessionCookieName = "scheduler_session"
	sessionLifetime   = 7 * 24 * time.Hour
	pbkdf2Iterations  = 120000
)

type authUser struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
	SessionHash string    `json:"-"`
}

type authContextKey struct{}

func currentUser(r *http.Request) authUser {
	user, _ := r.Context().Value(authContextKey{}).(authUser)
	return user
}

func authMiddleware(db *pgxpool.Pool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || cookie.Value == "" {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		tokenHash := hashToken(cookie.Value)
		var user authUser
		user.SessionHash = tokenHash
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		err = db.QueryRow(ctx, `
			SELECT u.id::text, u.email, u.role, u.created_at
			FROM auth_sessions s JOIN app_users u ON u.id = s.user_id
			WHERE s.token_hash = $1 AND s.expires_at > CURRENT_TIMESTAMP`, tokenHash,
		).Scan(&user.ID, &user.Email, &user.Role, &user.CreatedAt)
		if err != nil {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), authContextKey{}, user))
		next.ServeHTTP(w, r)
	})
}

func requireRole(role string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r).Role != role {
			http.Error(w, "Administrator access required", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func registerHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if !decodeAuthRequest(w, r, &request) {
			return
		}
		email := strings.ToLower(strings.TrimSpace(request.Email))
		if len(email) > 254 || !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
			http.Error(w, "Enter a valid email address", http.StatusBadRequest)
			return
		}
		if len(request.Password) < 10 || len(request.Password) > 72 {
			http.Error(w, "Password must be between 10 and 72 characters", http.StatusBadRequest)
			return
		}
		passwordHash, err := hashPassword(request.Password)
		if err != nil {
			http.Error(w, "Could not create account", http.StatusInternalServerError)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		tx, err := db.Begin(ctx)
		if err != nil {
			http.Error(w, "Could not create account", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(728391048)`); err != nil {
			http.Error(w, "Could not create account", http.StatusInternalServerError)
			return
		}
		var userCount int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM app_users`).Scan(&userCount); err != nil {
			http.Error(w, "Could not create account", http.StatusInternalServerError)
			return
		}
		role := "member"
		if userCount == 0 {
			role = "admin"
		}
		user, err := scanAuthUser(tx.QueryRow(ctx, `INSERT INTO app_users (email, password_hash, role) VALUES ($1, $2, $3) RETURNING id::text, email, role, created_at`, email, passwordHash, role))
		if err != nil {
			if strings.Contains(err.Error(), "duplicate key") {
				http.Error(w, "An account with this email already exists", http.StatusConflict)
			} else {
				http.Error(w, "Could not create account", http.StatusInternalServerError)
			}
			return
		}
		token, tokenHash, err := newSession()
		if err != nil {
			http.Error(w, "Could not create session", http.StatusInternalServerError)
			return
		}
		if _, err := tx.Exec(ctx, `INSERT INTO auth_sessions (token_hash, user_id, expires_at) VALUES ($1, $2::uuid, CURRENT_TIMESTAMP + $3 * INTERVAL '1 second')`, tokenHash, user.ID, int64(sessionLifetime.Seconds())); err != nil {
			http.Error(w, "Could not create session", http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			http.Error(w, "Could not create account", http.StatusInternalServerError)
			return
		}
		setSessionCookie(w, token)
		writeJSON(w, http.StatusCreated, user)
	}
}

func loginHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if !decodeAuthRequest(w, r, &request) {
			return
		}
		email := strings.ToLower(strings.TrimSpace(request.Email))
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		var user authUser
		var passwordHash string
		err := db.QueryRow(ctx, `SELECT id::text, email, role, created_at, password_hash FROM app_users WHERE email = $1`, email).Scan(&user.ID, &user.Email, &user.Role, &user.CreatedAt, &passwordHash)
		if err != nil || !verifyPassword(passwordHash, request.Password) {
			http.Error(w, "Email or password is incorrect", http.StatusUnauthorized)
			return
		}
		token, tokenHash, err := newSession()
		if err != nil {
			http.Error(w, "Could not create session", http.StatusInternalServerError)
			return
		}
		if _, err := db.Exec(ctx, `INSERT INTO auth_sessions (token_hash, user_id, expires_at) VALUES ($1, $2::uuid, CURRENT_TIMESTAMP + $3 * INTERVAL '1 second')`, tokenHash, user.ID, int64(sessionLifetime.Seconds())); err != nil {
			http.Error(w, "Could not create session", http.StatusInternalServerError)
			return
		}
		setSessionCookie(w, token)
		writeJSON(w, http.StatusOK, user)
	}
}

func meHandler(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, currentUser(r)) }

func logoutHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, _ = db.Exec(ctx, `DELETE FROM auth_sessions WHERE token_hash = $1`, hashToken(cookie.Value))
			cancel()
		}
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", HttpOnly: true, Secure: secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
	}
}

func decodeAuthRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "Invalid JSON request", http.StatusBadRequest)
		return false
	}
	return true
}

func scanAuthUser(row rowScanner) (authUser, error) {
	var user authUser
	err := row.Scan(&user.ID, &user.Email, &user.Role, &user.CreatedAt)
	return user, err
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	derived := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(derived)), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 10000 || iterations > 1000000 {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	expected, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(expected) != 32 {
		return false
	}
	actual := pbkdf2SHA256([]byte(password), salt, iterations, len(expected))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func pbkdf2SHA256(password, salt []byte, iterations, keyLength int) []byte {
	result := make([]byte, 0, keyLength)
	for block := uint32(1); len(result) < keyLength; block++ {
		mac := hmac.New(sha256.New, password)
		_, _ = mac.Write(salt)
		_, _ = mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := mac.Sum(nil)
		value := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			mac = hmac.New(sha256.New, password)
			_, _ = mac.Write(u)
			u = mac.Sum(nil)
			for j := range value {
				value[j] ^= u[j]
			}
		}
		result = append(result, value...)
	}
	return result[:keyLength]
}

func newSession() (string, string, error) {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return "", "", err
	}
	raw := hex.EncodeToString(token)
	return raw, hashToken(raw), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: token, Path: "/", HttpOnly: true, Secure: secureCookies(), SameSite: http.SameSiteLaxMode, Expires: time.Now().Add(sessionLifetime), MaxAge: int(sessionLifetime.Seconds())})
}

func secureCookies() bool { return strings.EqualFold(os.Getenv("COOKIE_SECURE"), "true") }
