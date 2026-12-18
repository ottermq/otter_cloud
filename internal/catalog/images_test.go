package catalog_test

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/ottermq/otter_cloud/internal/catalog"
	"github.com/ottermq/otter_cloud/internal/dbtest"
	"github.com/ottermq/otter_cloud/internal/instances"
)

func debian() catalog.Image {
	return catalog.Image{Code: "debian-13", Name: "Debian 13", JailDeckImage: "debian-13", LoginUser: "debian"}
}

func ubuntu() catalog.Image {
	return catalog.Image{Code: "ubuntu-2604", Name: "Ubuntu 26.04 LTS", JailDeckImage: "ubuntu-26.04", LoginUser: "ubuntu"}
}

// images.json parses, and every entry names one of JailDeck's catalog
// sources with that source's default user (#137 there).
func TestSeedImages(t *testing.T) {
	got, err := catalog.SeedImages()
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]string{"debian-13": "debian", "ubuntu-26.04": "ubuntu", "fedora-44": "fedora", "alpine-3.24": "alpine", "arch": "arch"}
	if len(got) != len(users) {
		t.Errorf("%d images, want %d", len(got), len(users))
	}
	for _, i := range got {
		if u, ok := users[i.JailDeckImage]; !ok || u != i.LoginUser {
			t.Errorf("image %s: template %s, user %s; not a JailDeck source with that user", i.Code, i.JailDeckImage, i.LoginUser)
		}
	}
}

func TestSyncImages(t *testing.T) {
	db := dbtest.New(t)
	ctx := context.Background()
	mig := db.ConnAs(dbtest.RoleMigrator)
	sync := func(is ...catalog.Image) []string {
		t.Helper()
		changes, err := catalog.SyncImages(ctx, mig, is)
		if err != nil {
			t.Fatal(err)
		}
		return changes
	}
	active := func() []string {
		t.Helper()
		rows, err := db.ConnAs(dbtest.RoleAPI).Query(ctx, `SELECT code FROM vm_images WHERE active ORDER BY code`)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		return out
	}

	// dbtest.New synced images.json already; start from two.
	sync(debian(), ubuntu())
	if got := active(); !slices.Equal(got, []string{"debian-13", "ubuntu-2604"}) {
		t.Fatalf("active = %q", got)
	}
	if c := sync(debian(), ubuntu()); len(c) != 0 {
		t.Errorf("same list again = %q, want no changes", c)
	}
	// Dropped: deactivated, and its template free for another code.
	other := ubuntu()
	other.Code, other.Name = "ubuntu-lts", "Ubuntu LTS"
	if c := sync(debian(), other); !slices.Equal(c, []string{"deactivated image ubuntu-2604", "added image ubuntu-lts"}) {
		t.Errorf("replace = %q", c)
	}
	renamed := debian()
	renamed.Name = "Debian 13 (trixie)"
	if c := sync(renamed, other); !slices.Equal(c, []string{"updated image debian-13"}) {
		t.Errorf("rename = %q", c)
	}
	if got := active(); !slices.Equal(got, []string{"debian-13", "ubuntu-lts"}) {
		t.Errorf("active = %q", got)
	}
}

func TestSyncImagesRefusesBad(t *testing.T) {
	db := dbtest.New(t)
	mig := db.ConnAs(dbtest.RoleMigrator)
	sameTemplate := ubuntu()
	sameTemplate.JailDeckImage = "debian-13"
	badUser := debian()
	badUser.LoginUser = "Root User"
	badTemplate := debian()
	badTemplate.JailDeckImage = "../etc"
	for name, is := range map[string][]catalog.Image{
		"twice":         {debian(), debian()},
		"same template": {debian(), sameTemplate},
		"bad user":      {badUser},
		"bad template":  {badTemplate},
	} {
		if _, err := catalog.SyncImages(context.Background(), mig, is); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The acceptance of #235: an image is offered only while a node that hosts
// VMs has it ready, and each node's worker records only its own node's.
func TestOfferedImages(t *testing.T) {
	db := dbtest.New(t)
	ctx := context.Background()
	admin := db.ConnAs(dbtest.RoleAdmin)
	for i, n := range []struct {
		name  string
		types []catalog.ServiceType
	}{
		{"node-vm", []catalog.ServiceType{catalog.PostgreSQL, catalog.VM}},
		{"node-db", []catalog.ServiceType{catalog.PostgreSQL}},
	} {
		if _, err := instances.AddNode(ctx, admin, instances.Node{Name: n.name, CapacityMemoryMB: 65536, CapacityStorageGB: 1000,
			TenantSubnet: netip.MustParsePrefix([]string{"10.64.0.0/22", "10.64.4.0/22"}[i]), ServiceTypes: n.types}); err != nil {
			t.Fatal(err)
		}
	}
	vmWorker, dbWorker := db.ConnAs(db.NodeRole("node-vm")), db.ConnAs(db.NodeRole("node-db"))
	api := db.ConnAs(dbtest.RoleAPI)
	offered := func() map[string]int {
		t.Helper()
		is, err := catalog.OfferedImages(ctx, api)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, i := range is {
			out[i.Code] = i.MinDiskGB
		}
		return out
	}
	if got := offered(); len(got) != 0 {
		t.Errorf("before any node reports: %v, want none", got)
	}

	const gib = 1 << 30
	if err := catalog.RecordNodeImages(ctx, vmWorker, []catalog.NodeImage{
		{Name: "debian-13", Ready: true, SizeBytes: 3*gib + 1},
		{Name: "fedora-44", Ready: false, SizeBytes: 5 * gib}, // still being written
		{Name: "my-own", Ready: true, SizeBytes: gib},         // in no catalog entry
	}); err != nil {
		t.Fatal(err)
	}
	// Ready on a node that hosts no VMs: not offered.
	if err := catalog.RecordNodeImages(ctx, dbWorker, []catalog.NodeImage{{Name: "ubuntu-26.04", Ready: true, SizeBytes: gib}}); err != nil {
		t.Fatal(err)
	}
	if got := offered(); len(got) != 1 || got["debian-13"] != 4 {
		t.Errorf("offered = %v, want debian-13 only, with 4 GB (3 GiB and a byte, rounded up)", got)
	}
	if o, err := catalog.OfferedImageByCode(ctx, api, "debian-13"); err != nil || o.LoginUser != "debian" {
		t.Errorf("by code = %+v, %v", o, err)
	}
	if _, err := catalog.OfferedImageByCode(ctx, api, "fedora-44"); err != catalog.ErrImageNotFound {
		t.Errorf("an image not ready: %v, want ErrImageNotFound", err)
	}

	// Each worker replaces only its own node's rows.
	if err := catalog.RecordNodeImages(ctx, dbWorker, nil); err != nil {
		t.Fatal(err)
	}
	var vmRows int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM node_vm_images n JOIN infrastructure_nodes i ON i.id = n.node_id WHERE i.name = 'node-vm'`).Scan(&vmRows); err != nil || vmRows != 3 {
		t.Errorf("node-vm rows after node-db's empty report = %d, %v; want 3", vmRows, err)
	}
	if _, err := dbWorker.Exec(ctx, `UPDATE node_vm_images SET ready = false`); err != nil {
		t.Fatal(err)
	}
	if got := offered(); got["debian-13"] != 4 {
		t.Errorf("after node-db's worker tried to touch node-vm's rows: %v", got)
	}

	// The image gone from the node: no longer offered.
	if err := catalog.RecordNodeImages(ctx, vmWorker, []catalog.NodeImage{{Name: "fedora-44", Ready: true, SizeBytes: 5 * gib}}); err != nil {
		t.Fatal(err)
	}
	if got := offered(); len(got) != 1 || got["fedora-44"] != 5 {
		t.Errorf("after debian-13 went: %v, want fedora-44 only", got)
	}

	// A draining node offers nothing new.
	if _, err := admin.Exec(ctx, `UPDATE infrastructure_nodes SET status = 'draining' WHERE name = 'node-vm'`); err != nil {
		t.Fatal(err)
	}
	if got := offered(); len(got) != 0 {
		t.Errorf("node draining: %v, want none", got)
	}
}
