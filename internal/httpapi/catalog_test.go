package httpapi_test

import (
	"context"
	"net/http"
	"net/netip"
	"reflect"
	"testing"

	"github.com/ottermq/otter_cloud/internal/catalog"
	"github.com/ottermq/otter_cloud/internal/dbtest"
	"github.com/ottermq/otter_cloud/internal/instances"
)

// signedUp is a browser logged in as a new user.
func (e *env) signedUp(email string) *http.Client {
	e.t.Helper()
	browser := e.client()
	resp, body := e.do(browser, "POST", "/api/signup",
		`{"token":"`+e.invite(email)+`","password":"`+goodPassword+`","account_name":"Lab"}`)
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("signup: %d %v", resp.StatusCode, body)
	}
	return browser
}

func TestCatalog(t *testing.T) {
	e := newEnv(t)

	resp, _ := e.do(e.client(), "GET", "/api/catalog", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a session: %d, want 401", resp.StatusCode)
	}

	resp, body := e.do(e.signedUp("ana@example.com"), "GET", "/api/catalog", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("catalog: %d %v", resp.StatusCode, body)
	}
	want := map[string]any{"service_types": []any{map[string]any{
		"code": "postgresql", "name": "PostgreSQL",
		"flavors": []any{
			map[string]any{"code": "db-small", "service_type": "postgresql", "name": "Small", "storage_gb": 2.0, "max_connections": 20.0},
			map[string]any{"code": "db-medium", "service_type": "postgresql", "name": "Medium", "storage_gb": 5.0, "max_connections": 30.0},
		},
	}}}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("catalog = %v\nwant      %v", body, want)
	}
}

func TestCatalogLeavesOutInactiveFlavors(t *testing.T) {
	e := newEnv(t)
	// Drop every flavor from the file: all are deactivated, and a service
	// type with nothing to choose disappears.
	if _, err := catalog.Sync(context.Background(), e.db.ConnAs(dbtest.RoleMigrator), nil); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(e.signedUp("ana@example.com"), "GET", "/api/catalog", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("catalog: %d %v", resp.StatusCode, body)
	}
	if types, _ := body["service_types"].([]any); types == nil || len(types) != 0 {
		t.Errorf("service_types = %v, want an empty list", body["service_types"])
	}
}

// VMs are offered only once a node that hosts them has an image ready
// (#235); until then the catalog lists databases alone, as TestCatalog
// shows.
func TestCatalogOffersVMsWithAnImage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := instances.AddNode(ctx, e.db.ConnAs(dbtest.RoleAdmin), instances.Node{Name: "node-vm", CapacityMemoryMB: 65536,
		CapacityStorageGB: 1000, TenantSubnet: netip.MustParsePrefix("10.64.0.0/22"),
		ServiceTypes: []catalog.ServiceType{catalog.PostgreSQL, catalog.VM}}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.RecordNodeImages(ctx, e.db.ConnAs(e.db.NodeRole("node-vm")),
		[]catalog.NodeImage{{Name: "debian-13", Ready: true, SizeBytes: 3 << 30}}); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(e.signedUp("ana@example.com"), "GET", "/api/catalog", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("catalog: %d %v", resp.StatusCode, body)
	}
	types, _ := body["service_types"].([]any)
	if len(types) != 2 {
		t.Fatalf("service_types = %v, want postgresql and vm", types)
	}
	want := map[string]any{
		"code": "vm", "name": "Virtual machine",
		"flavors": []any{
			map[string]any{"code": "vm-small", "service_type": "vm", "name": "Small", "storage_gb": 20.0, "memory_mb": 1024.0, "vcpu": 1.0},
			map[string]any{"code": "vm-medium", "service_type": "vm", "name": "Medium", "storage_gb": 40.0, "memory_mb": 2048.0, "vcpu": 2.0},
		},
		"images": []any{map[string]any{"code": "debian-13", "name": "Debian 13 (trixie)", "login_user": "debian", "min_disk_gb": 3.0}},
	}
	if !reflect.DeepEqual(types[1], want) {
		t.Errorf("vm = %v\nwant %v", types[1], want)
	}
}
