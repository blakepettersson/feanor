package gitprovider

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// CreateRepository's decisions, without a server; the httptest cases in
// gitprovider_test.go cover the requests around them.

func TestCreateFailure(t *testing.T) {
	clash := errors.New("422: Repository creation failed: name already exists on this account")
	for _, tc := range []struct {
		name   string
		status int
		err    error
		exists bool
		want   string // "" = no error
	}{
		{"created", http.StatusCreated, nil, false, ""},
		{"name clash", http.StatusUnprocessableEntity, clash, true, "already exists"},
		// The clash is found past the part of the body the message quotes.
		{"name clash deep in a long body", http.StatusUnprocessableEntity, &apiError{
			call: "POST /orgs/acme/repos", status: "422",
			body: []byte(`{"message":"Repository creation failed.","errors":[` + strings.Repeat(`{"message":"x"},`, 100) + `{"message":"name already exists on this account"}]}`),
		}, true, "Repository creation failed"},
		{"other validation failure", http.StatusUnprocessableEntity, errors.New("422: name is too long"), false, "create repo: 422"},
		{"no response", 0, errors.New("connection reset"), false, "unclear whether GitHub created svc"},
		{"server error", http.StatusBadGateway, errors.New("502"), false, "unclear whether"},
		{"unreadable success", http.StatusCreated, errors.New("bad JSON"), false, "unclear whether"},
		{"forbidden", http.StatusForbidden, errors.New("403"), false, "create repo: 403"},
	} {
		err := createFailure(tc.status, tc.err, "svc")
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) || errors.Is(err, ErrRepoExists) != tc.exists {
			t.Errorf("%s: %v, want %q (exists %v)", tc.name, err, tc.want, tc.exists)
		}
	}
}

func TestBranchRetry(t *testing.T) {
	for _, tc := range []struct {
		attempt, status int
		wait            time.Duration
		again           bool
	}{
		{0, http.StatusNotFound, 500 * time.Millisecond, true},
		{2, http.StatusConflict, 1500 * time.Millisecond, true},
		{branchRetries - 1, http.StatusNotFound, branchRetries * 500 * time.Millisecond, true},
		{branchRetries, http.StatusNotFound, 0, false},
		{0, http.StatusForbidden, 0, false},
		{0, 0, 0, false},
	} {
		wait, again := branchRetry(tc.attempt, tc.status)
		if wait != tc.wait || again != tc.again {
			t.Errorf("attempt %d, status %d: %v, %v; want %v, %v", tc.attempt, tc.status, wait, again, tc.wait, tc.again)
		}
	}
}
