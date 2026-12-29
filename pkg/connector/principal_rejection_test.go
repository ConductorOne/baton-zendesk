package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-zendesk/pkg/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	getPrincipalCall     = "GET /users/42.json"
	createMembershipCall = "POST /group_memberships.json"
)

// membershipFake serves user 42 and group membership creation, recording every
// request so tests can assert which calls were, and were not, made.
type membershipFake struct {
	userRole     string
	createStatus int

	mu      sync.Mutex
	calls   []string
	created []map[string]any
}

func (f *membershipFake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *membershipFake) memberships() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.created...)
}

func (f *membershipFake) client(t *testing.T) *client.ZendeskClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		call := r.Method + " " + r.URL.Path
		f.calls = append(f.calls, call)
		w.Header().Set("Content-Type", "application/json")

		switch call {
		case getPrincipalCall:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": zendeskUser(42, "person@example.com", f.userRole, true, false),
			})
		case createMembershipCall:
			if f.createStatus != http.StatusCreated {
				w.WriteHeader(f.createStatus)
				_, _ = w.Write([]byte(`{"error":"Forbidden","description":"You do not have access to this page"}`))
				return
			}
			var body struct {
				Membership map[string]any `json:"group_membership"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.created = append(f.created, body.Membership)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"group_membership": map[string]any{"id": 7, "user_id": 42, "group_id": 10},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return newTeamMemberTestClient(t, srv.URL)
}

func testResource(resourceType *v2.ResourceType, id string) *v2.Resource {
	return &v2.Resource{Id: &v2.ResourceId{ResourceType: resourceType.Id, Resource: id}}
}

func testEntitlement(resourceType *v2.ResourceType) *v2.Entitlement {
	return &v2.Entitlement{Resource: testResource(resourceType, "10"), Slug: memberEntitlement}
}

func TestPrincipalRejectionsAreInvalidArgument(t *testing.T) {
	ctx := context.Background()
	wrongType := testResource(resourceTypeGroup, "42")
	teamMember := testResource(resourceTypeTeam, "42")

	for _, tc := range []struct {
		name      string
		operation string
		call      func(c *client.ZendeskClient) error
		message   string
		requests  []string
	}{
		{
			name:      "group grant to a wrong principal type",
			operation: "grant",
			call: func(c *client.ZendeskClient) error {
				_, _, err := groupBuilder(c).Grant(ctx, wrongType, testEntitlement(resourceTypeGroup))
				return err
			},
			message: "baton-zendesk: only users can be granted team membership",
		},
		{
			name:      "group grant to an end-user",
			operation: "grant",
			call: func(c *client.ZendeskClient) error {
				_, _, err := groupBuilder(c).Grant(ctx, teamMember, testEntitlement(resourceTypeGroup))
				return err
			},
			message:  "baton-zendesk: user must be a team member",
			requests: []string{getPrincipalCall},
		},
		{
			name:      "group revoke from a wrong principal type",
			operation: "revoke",
			call: func(c *client.ZendeskClient) error {
				_, err := groupBuilder(c).Revoke(ctx, &v2.Grant{Principal: wrongType, Entitlement: testEntitlement(resourceTypeGroup)})
				return err
			},
			message: "baton-zendesk: only team members can have group membership revoked",
		},
		{
			name:      "organization grant to a wrong principal type",
			operation: "grant",
			call: func(c *client.ZendeskClient) error {
				_, _, err := orgBuilder(c, nil).Grant(ctx, wrongType, testEntitlement(resourceTypeOrg))
				return err
			},
			message: "baton-zendesk: only users can be granted organization membership",
		},
		{
			name:      "organization revoke from a wrong principal type",
			operation: "revoke",
			call: func(c *client.ZendeskClient) error {
				_, err := orgBuilder(c, nil).Revoke(ctx, &v2.Grant{Principal: wrongType, Entitlement: testEntitlement(resourceTypeOrg)})
				return err
			},
			message: "baton-zendesk: only users can have organization membership revoked",
		},
		{
			name:      "role grant to a wrong principal type",
			operation: "grant",
			call: func(c *client.ZendeskClient) error {
				_, _, err := roleBuilder(c).Grant(ctx, wrongType, testEntitlement(resourceTypeRole))
				return err
			},
			message: "baton-zendesk: only team members can be granted role membership",
		},
		{
			name:      "role revoke from a wrong principal type",
			operation: "revoke",
			call: func(c *client.ZendeskClient) error {
				_, err := roleBuilder(c).Revoke(ctx, &v2.Grant{Principal: wrongType, Entitlement: testEntitlement(resourceTypeRole)})
				return err
			},
			message: `baton-zendesk: only team members can have role revoked, got "group"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &membershipFake{userRole: "end-user", createStatus: http.StatusCreated}
			err := tc.call(fake.client(t))

			requireError(t, err)
			requireEqual(t, codes.InvalidArgument, status.Code(err), "err: %v", err)
			requireEqual(t, tc.message, status.Convert(err).Message())
			requireEqual(t, tc.requests, fake.requests())

			// The SDK wraps provisioning errors this way before returning them.
			wrapped := fmt.Errorf("%s failed: %w", tc.operation, err)
			requireEqual(t, codes.InvalidArgument, status.Code(wrapped), "err: %v", wrapped)
			requireErrorContains(t, wrapped, tc.message)
		})
	}
}

func TestGroupGrantToAgentCreatesMembership(t *testing.T) {
	fake := &membershipFake{userRole: "agent", createStatus: http.StatusCreated}
	_, _, err := groupBuilder(fake.client(t)).Grant(context.Background(), testResource(resourceTypeTeam, "42"), testEntitlement(resourceTypeGroup))

	requireNoError(t, err)
	requireEqual(t, []string{getPrincipalCall, createMembershipCall}, fake.requests())
	created := fake.memberships()
	requireEqual(t, 1, len(created))
	requireEqual(t, float64(42), created[0]["user_id"])
	requireEqual(t, float64(10), created[0]["group_id"])
}

func TestGroupGrantAPIErrorKeepsItsCode(t *testing.T) {
	fake := &membershipFake{userRole: "agent", createStatus: http.StatusForbidden}
	_, _, err := groupBuilder(fake.client(t)).Grant(context.Background(), testResource(resourceTypeTeam, "42"), testEntitlement(resourceTypeGroup))

	requireError(t, err)
	requireEqual(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	requireEqual(t, []string{getPrincipalCall, createMembershipCall}, fake.requests())
}
