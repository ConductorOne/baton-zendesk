package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const roleTestUserPath = "/users/42.json"

// fakeRoleUser is a Zendesk user whose custom role changes only through a PUT.
type fakeRoleUser struct {
	mu        sync.Mutex
	role      string // raw JSON value of custom_role_id
	getStatus int    // non-zero makes GET fail with this status
	getBody   string // non-empty replaces the GET response body
	putStatus int    // non-zero makes PUT fail with this status
	gets      int
	putBodies []string
	other     []string
}

func (f *fakeRoleUser) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	fail := 0
	switch {
	case r.URL.Path == roleTestUserPath && r.Method == http.MethodGet:
		f.gets++
		fail = f.getStatus
		if f.getBody != "" {
			_, _ = io.WriteString(w, f.getBody)
			return
		}
	case r.URL.Path == roleTestUserPath && r.Method == http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.putBodies = append(f.putBodies, strings.TrimSpace(string(body)))
		fail = f.putStatus
		if fail == 0 {
			f.role = "null"
		}
	default:
		f.other = append(f.other, r.Method+" "+r.URL.Path)
		fail = http.StatusNotFound
	}
	if fail != 0 {
		w.WriteHeader(fail)
		_, _ = io.WriteString(w, `{"error":"test failure"}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"user":{"id":42,"role":"agent","custom_role_id":%s}}`, f.role)
}

func TestRoleRevoke(t *testing.T) {
	const (
		r1        = "1001"
		r2        = "2002"
		none      = "null"
		clearBody = `{"user":{"custom_role_id":null}}`
	)

	tests := []struct {
		name               string
		grantRole          string
		currentRole        string
		getStatus          int
		getBody            string
		putStatus          int
		wantRole           string
		wantGets           int
		wantPuts           int
		wantAlreadyRevoked bool
		wantErr            string
		wantCode           codes.Code
		wantCause          error
	}{
		{name: "holds the revoked role", grantRole: r1, currentRole: r1, wantRole: none, wantGets: 1, wantPuts: 1},
		{name: "holds another role", grantRole: r1, currentRole: r2, wantRole: r2, wantGets: 1, wantAlreadyRevoked: true},
		{name: "holds no custom role", grantRole: r1, currentRole: none, wantRole: none, wantGets: 1, wantAlreadyRevoked: true},
		{name: "user missing on read", grantRole: r1, currentRole: r1, getStatus: http.StatusNotFound, wantRole: r1, wantGets: 1, wantAlreadyRevoked: true},
		{name: "user missing on write", grantRole: r1, currentRole: r1, putStatus: http.StatusNotFound, wantRole: r1, wantGets: 1, wantPuts: 1, wantAlreadyRevoked: true},
		{
			name: "read fails", grantRole: r1, currentRole: r1, getStatus: http.StatusForbidden,
			wantRole: r1, wantGets: 1, wantErr: "baton-zendesk: failed to get user 42", wantCode: codes.PermissionDenied,
		},
		{
			name: "read returns an empty body", grantRole: r1, currentRole: r1, getBody: `{}`,
			wantRole: r1, wantGets: 1, wantErr: "baton-zendesk: expected user 42", wantCode: codes.Unavailable,
		},
		{
			name: "read returns a different user", grantRole: r1, currentRole: r1, getBody: `{"user":{"id":43,"role":"agent","custom_role_id":1001}}`,
			wantRole: r1, wantGets: 1, wantErr: "baton-zendesk: expected user 42", wantCode: codes.Unavailable,
		},
		{
			name: "write fails", grantRole: r1, currentRole: r1, putStatus: http.StatusForbidden,
			wantRole: r1, wantGets: 1, wantPuts: 1, wantErr: "baton-zendesk: failed to revoke custom role from user 42", wantCode: codes.PermissionDenied,
		},
		{
			name: "invalid role id", grantRole: "not-a-number", currentRole: r1,
			wantRole: r1, wantErr: "baton-zendesk: invalid role id", wantCode: codes.InvalidArgument, wantCause: strconv.ErrSyntax,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeRoleUser{role: tt.currentRole, getStatus: tt.getStatus, getBody: tt.getBody, putStatus: tt.putStatus}
			srv := httptest.NewServer(fake)
			defer srv.Close()

			g := &v2.Grant{
				Principal: &v2.Resource{Id: &v2.ResourceId{ResourceType: resourceTypeTeam.Id, Resource: "42"}},
				Entitlement: &v2.Entitlement{
					Slug:     "agent",
					Resource: &v2.Resource{Id: &v2.ResourceId{ResourceType: resourceTypeRole.Id, Resource: tt.grantRole}},
				},
			}
			annos, err := roleBuilder(newTeamMemberTestClient(t, srv.URL)).Revoke(context.Background(), g)

			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("Revoke: unexpected error: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Revoke error = %v, want it to contain %q", err, tt.wantErr)
				}
				if got := status.Code(err); got != tt.wantCode {
					t.Errorf("Revoke error code = %v, want %v", got, tt.wantCode)
				}
				if tt.wantCause != nil && !errors.Is(err, tt.wantCause) {
					t.Errorf("Revoke error = %v, want it to wrap %v", err, tt.wantCause)
				}
			}
			if got := annos.Contains(&v2.GrantAlreadyRevoked{}); got != tt.wantAlreadyRevoked {
				t.Errorf("GrantAlreadyRevoked = %v, want %v", got, tt.wantAlreadyRevoked)
			}

			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.role != tt.wantRole {
				t.Errorf("final custom_role_id = %s, want %s", fake.role, tt.wantRole)
			}
			if fake.gets != tt.wantGets {
				t.Errorf("GET count = %d, want %d", fake.gets, tt.wantGets)
			}
			if len(fake.putBodies) != tt.wantPuts {
				t.Errorf("PUT count = %d, want %d", len(fake.putBodies), tt.wantPuts)
			}
			for _, body := range fake.putBodies {
				if body != clearBody {
					t.Errorf("PUT body = %s, want %s", body, clearBody)
				}
			}
			if len(fake.other) != 0 {
				t.Errorf("unexpected requests: %v", fake.other)
			}
		})
	}
}
