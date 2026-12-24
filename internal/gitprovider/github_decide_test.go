package gitprovider

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CreateRepository's decisions, without a server; the httptest cases in
// gitprovider_test.go cover the requests around them.

func TestCreateFailure(t *testing.T) {
	clash := &apiError{call: "POST /orgs/acme/repos", status: "422", body: []byte(`{"message":"Repository creation failed.","errors":[{"message":"name already exists on this account"}]}`)}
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
		{"other validation failure", http.StatusUnprocessableEntity, &apiError{call: "POST /orgs/acme/repos", status: "422", body: []byte(`{"message":"name is too long"}`)}, false, "name is too long"},
		// Only GitHub's own message counts: an error that isn't its answer
		// (here, a body cut off mid-read) is not a clash, whatever it says.
		{"not GitHub's message", http.StatusUnprocessableEntity, errors.New("read body: name already exists"), false, "create repo: read body"},
		{"no response", 0, errors.New("connection reset"), false, "unclear whether GitHub created svc"},
		{"server error", http.StatusBadGateway, errors.New("502"), false, "unclear whether"},
		{"unreadable success", http.StatusCreated, errors.New("bad JSON"), false, "unclear whether"},
		{"forbidden", http.StatusForbidden, errors.New("403"), false, "create repo: 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := createFailure(tc.status, tc.err, "svc")
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			if tc.exists {
				assert.ErrorIs(t, err, ErrRepoExists)
			} else {
				assert.NotErrorIs(t, err, ErrRepoExists)
			}
		})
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
		assert.Equal(t, tc.wait, wait, "attempt %d, status %d: wait", tc.attempt, tc.status)
		assert.Equal(t, tc.again, again, "attempt %d, status %d: again", tc.attempt, tc.status)
	}
}
