package instances_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ottermq/otter_cloud/internal/billing"
	"github.com/ottermq/otter_cloud/internal/catalog"
	"github.com/ottermq/otter_cloud/internal/dbtest"
	"github.com/ottermq/otter_cloud/internal/identity"
	"github.com/ottermq/otter_cloud/internal/instances"
)

func authorizedKey(t *testing.T, pub any) string {
	t.Helper()
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func ed25519Key(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return authorizedKey(t, pub)
}

func TestNormalizeSSHKey(t *testing.T) {
	ed := ed25519Key(t)
	if got, err := instances.NormalizeSSHKey("  " + ed + " ana@laptop\n"); err != nil || got != ed {
		t.Errorf("ed25519 with a comment = %q, %v; want the key alone", got, err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	big, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instances.NormalizeSSHKey(authorizedKey(t, &big.PublicKey)); err != nil {
		t.Errorf("RSA 3072: %v", err)
	}
	for name, k := range map[string]string{
		"RSA 2048":    authorizedKey(t, &small.PublicKey),
		"options":     `command="sh" ` + ed,
		"two keys":    ed + "\n" + ed,
		"empty":       "",
		"not a key":   "ssh-ed25519 bm90IGEga2V5",
		"private key": "-----BEGIN OPENSSH PRIVATE KEY-----",
	} {
		if _, err := instances.NormalizeSSHKey(k); !errors.Is(err, instances.ErrInvalidSSHKey) {
			t.Errorf("%s: %v, want ErrInvalidSSHKey", name, err)
		}
	}
}

// vmFixture is a node that hosts databases and VMs, with a cluster that
// reserves 2 GB and 60 GB of it, and debian-13 ready.
func newVMFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, db: dbtest.New(t)}
	f.vmNode("node-01", "10.64.0.0/22", 8192, 4)
	if _, err := instances.AddCluster(context.Background(), f.db.ConnAs(dbtest.RoleAdmin), cluster("pgc1", "node-01", "10.64.0.10")); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) vmNode(name, subnet string, memoryMB, vcpu int) {
	f.t.Helper()
	ctx := context.Background()
	n := node(name, subnet)
	n.CapacityMemoryMB, n.CapacityVCPU = memoryMB, vcpu
	n.ServiceTypes = []catalog.ServiceType{catalog.PostgreSQL, catalog.VM}
	if _, err := instances.AddNode(ctx, f.db.ConnAs(dbtest.RoleAdmin), n); err != nil {
		f.t.Fatal(err)
	}
	if err := catalog.RecordNodeImages(ctx, f.db.ConnAs(f.db.NodeRole(name)),
		[]catalog.NodeImage{{Name: "debian-13", Ready: true, SizeBytes: 3 << 30}}); err != nil {
		f.t.Fatal(err)
	}
}

// vmCustomer is a user subscribed to plan, which must grant VMs.
func (f *fixture) vmCustomer(email, plan string) (string, string) {
	f.t.Helper()
	ctx := context.Background()
	u, err := identity.CreateUser(ctx, f.db.ConnAs(dbtest.RoleAPI), identity.NewUser{Email: email, Password: "correct horse battery staple"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := billing.Subscribe(ctx, f.db.ConnAs(dbtest.RoleAdmin), u.AccountID, plan); err != nil {
		f.t.Fatal(err)
	}
	return u.AccountID, "user:" + u.ID
}

func (f *fixture) vm(account, actor, name, flavor string) (instances.Created, error) {
	f.t.Helper()
	return create(context.Background(), f.db.ConnAs(dbtest.RoleAPI), instances.CreateRequest{AccountID: account, Name: name,
		FlavorCode: flavor, RequestedBy: actor, ImageCode: "debian-13", SSHKey: ed25519Key(f.t) + " ana@laptop"})
}

func TestCreateVM(t *testing.T) {
	f := newVMFixture(t)
	account, actor := f.vmCustomer("ana@example.com", "founder-vms")
	c, err := f.vm(account, actor, "web", "vm-small")
	if err != nil {
		t.Fatal(err)
	}
	in := c.Instance
	if in.ServiceType != catalog.VM || in.ClusterID != "" || in.NodeID == "" || in.ImageCode == nil || *in.ImageCode != "debian-13" ||
		in.Status != "provisioning" || c.Password != "" || c.Operation.Kind != "create" {
		t.Errorf("created = %+v", c)
	}
	var memory, vcpu int
	var key string
	if err := f.db.ConnAs(dbtest.RoleAPI).QueryRow(context.Background(),
		`SELECT memory_mb, vcpu, ssh_public_key FROM instances WHERE id = $1`, in.ID).Scan(&memory, &vcpu, &key); err != nil {
		t.Fatal(err)
	}
	if memory != 1024 || vcpu != 1 || !strings.HasPrefix(key, "ssh-ed25519 ") || strings.Contains(key, "laptop") {
		t.Errorf("allocation %d MB, %d vCPU, key %q: want the flavor's, and the key without its comment", memory, vcpu, key)
	}
	// A VM counts against the VM limits, not the database ones.
	if _, err := f.create(account, actor, "db1", "db-small"); err != nil {
		t.Errorf("a database beside a VM: %v", err)
	}
	if _, err := f.create(account, actor, "db2", "db-small"); err != nil {
		t.Errorf("the second database: %v", err)
	}
}

func TestCreateVMRefuses(t *testing.T) {
	f := newVMFixture(t)
	account, actor := f.vmCustomer("ana@example.com", "founder-vms")
	dbOnly, dbActor := f.customer("bea@example.com", true)
	ctx := context.Background()
	key := ed25519Key(t)
	exp := time.Now().Add(48 * time.Hour)
	for name, c := range map[string]struct {
		r    instances.CreateRequest
		want error
	}{
		"no VMs in the plan": {instances.CreateRequest{AccountID: dbOnly, RequestedBy: dbActor, FlavorCode: "vm-small", ImageCode: "debian-13", SSHKey: key}, nil},
		"unknown image":      {instances.CreateRequest{FlavorCode: "vm-small", ImageCode: "plan9", SSHKey: key}, catalog.ErrImageNotFound},
		"image not ready":    {instances.CreateRequest{FlavorCode: "vm-small", ImageCode: "fedora-44", SSHKey: key}, catalog.ErrImageNotFound},
		"bad key":            {instances.CreateRequest{FlavorCode: "vm-small", ImageCode: "debian-13", SSHKey: "hello"}, instances.ErrInvalidSSHKey},
		"expiry":             {instances.CreateRequest{FlavorCode: "vm-small", ImageCode: "debian-13", SSHKey: key, ExpiresAt: &exp}, instances.ErrVMExpiry},
		"ephemeral":          {instances.CreateRequest{FlavorCode: "vm-small", ImageCode: "debian-13", SSHKey: key, Ephemeral: true}, instances.ErrVMExpiry},
	} {
		r := c.r
		if r.AccountID == "" {
			r.AccountID, r.RequestedBy = account, actor
		}
		r.Name = "web"
		_, err := create(ctx, f.db.ConnAs(dbtest.RoleAPI), r)
		var q *instances.QuotaError
		switch {
		case c.want == nil && !(errors.As(err, &q) && q.Limit == "vms"):
			t.Errorf("%s: %v, want a quota error on vms", name, err)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}

	// An image bigger than the flavor's disk.
	if err := catalog.RecordNodeImages(ctx, f.db.ConnAs(f.db.NodeRole("node-01")),
		[]catalog.NodeImage{{Name: "debian-13", Ready: true, SizeBytes: 30 << 30}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.vm(account, actor, "web", "vm-small"); !errors.Is(err, instances.ErrImageTooBig) {
		t.Errorf("30 GB image on a 20 GB disk: %v, want ErrImageTooBig", err)
	}
}

// The quota names the VM limit it hits: the count, then memory.
func TestCreateVMOverQuota(t *testing.T) {
	f := newVMFixture(t)
	account, actor := f.vmCustomer("ana@example.com", "founder-vms") // 2 VMs, 4096 MB, 4 vCPU, 80 GB
	if _, err := f.vm(account, actor, "vm-a", "vm-medium"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.vm(account, actor, "vm-b", "vm-medium"); err != nil {
		t.Fatal(err)
	}
	var q *instances.QuotaError
	if _, err := f.vm(account, actor, "vm-c", "vm-small"); !errors.As(err, &q) || q.Limit != "vms" {
		t.Errorf("third VM: %v, want a quota error on vms", err)
	}
}

// The acceptance of #236: 20 parallel creates against a count of 1 make
// exactly 1.
func TestCreateVMParallelAgainstQuota(t *testing.T) {
	f := newVMFixture(t)
	ctx := context.Background()
	one := billing.Plan{Code: "one-vm", Name: "One VM", Currency: "BRL", Interval: "none",
		Limits: billing.Limits{VMs: 1, VMStorageGB: 100, MemoryMB: 8192, VCPU: 8}}
	seed, err := billing.Seed()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := billing.SyncPlans(ctx, f.db.ConnAs(dbtest.RoleMigrator), append(seed, one)); err != nil {
		t.Fatal(err)
	}
	account, actor := f.vmCustomer("ana@example.com", "one-vm")
	pool := f.db.PoolAs(dbtest.RoleAPI)
	key := ed25519Key(t)
	var (
		wg              sync.WaitGroup
		mu              sync.Mutex
		created, quotas int
		other           []error
	)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := create(ctx, pool, instances.CreateRequest{AccountID: account, Name: fmt.Sprintf("vm-%d", i),
				FlavorCode: "vm-small", RequestedBy: actor, ImageCode: "debian-13", SSHKey: key})
			mu.Lock()
			defer mu.Unlock()
			var q *instances.QuotaError
			switch {
			case err == nil:
				created++
			case errors.As(err, &q) && q.Limit == "vms":
				quotas++
			default:
				other = append(other, err)
			}
		}()
	}
	wg.Wait()
	if created != 1 || quotas != 19 || len(other) != 0 {
		t.Errorf("created %d, over quota %d, other %v; want 1 and 19", created, quotas, other)
	}
}

// Placement (#236): a node with the memory, vCPUs and disk free; the one
// with the most free memory; never a draining one; and an account's VMs
// on one node, where its network is.
func TestCreateVMPlacement(t *testing.T) {
	f := newVMFixture(t)                         // node-01: 8192 MB, 2048 held by its cluster
	f.vmNode("node-02", "10.64.4.0/22", 4096, 4) // no cluster: 4096 free
	account, actor := f.vmCustomer("ana@example.com", "founder-vms")
	nodeOf := func(c instances.Created) string {
		t.Helper()
		var name string
		if err := f.db.ConnAs(dbtest.RoleAPI).QueryRow(context.Background(),
			`SELECT name FROM infrastructure_nodes WHERE id = $1`, c.Instance.NodeID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	c, err := f.vm(account, actor, "vm-a", "vm-small")
	if err != nil || nodeOf(c) != "node-01" {
		t.Fatalf("first VM: %v, want node-01, with 6144 MB free against node-02's 4096", err)
	}

	// Another account goes where there is most memory: node-01 has 5120
	// left, node-02 4096.
	other, otherActor := f.vmCustomer("bea@example.com", "founder-vms")
	if c, err := f.vm(other, otherActor, "vm-a", "vm-small"); err != nil || nodeOf(c) != "node-01" {
		t.Errorf("bea's first VM: %v, want node-01", err)
	}
	// Draining node-01: bea's next VM has nowhere to go, since her network
	// is on node-01; a new account goes to node-02.
	if _, err := instances.SetNodeStatus(context.Background(), f.db.ConnAs(dbtest.RoleAdmin), "node-01", instances.StatusDraining); err != nil {
		t.Fatal(err)
	}
	if _, err := f.vm(other, otherActor, "vm-b", "vm-small"); !errors.Is(err, instances.ErrNoVMCapacity) {
		t.Errorf("bea's second VM with her node draining: %v, want ErrNoVMCapacity", err)
	}
	third, thirdActor := f.vmCustomer("cid@example.com", "founder-vms")
	if c, err := f.vm(third, thirdActor, "vm-a", "vm-medium"); err != nil || nodeOf(c) != "node-02" {
		t.Errorf("cid's VM with node-01 draining: %v, want node-02", err)
	}
	// node-02 has room for one more medium VM, then none.
	fourth, fourthActor := f.vmCustomer("dan@example.com", "founder-vms")
	if _, err := f.vm(fourth, fourthActor, "vm-a", "vm-medium"); err != nil {
		t.Errorf("dan's VM: %v", err)
	}
	if _, err := f.vm(fourth, fourthActor, "vm-b", "vm-small"); !errors.Is(err, instances.ErrNoVMCapacity) {
		t.Errorf("node-02 full: %v, want ErrNoVMCapacity", err)
	}
}

func TestCreateVMIdempotencyKey(t *testing.T) {
	f := newVMFixture(t)
	account, actor := f.vmCustomer("ana@example.com", "founder-vms")
	api := f.db.ConnAs(dbtest.RoleAPI)
	r := instances.CreateRequest{AccountID: account, Name: "web", FlavorCode: "vm-small", RequestedBy: actor,
		ImageCode: "debian-13", SSHKey: ed25519Key(t), IdempotencyKey: "k1"}
	first, err := create(context.Background(), api, r)
	if err != nil {
		t.Fatal(err)
	}
	again, err := create(context.Background(), api, r)
	if err != nil || !again.Replayed || again.Instance.ID != first.Instance.ID {
		t.Errorf("replay = %+v, %v", again, err)
	}
	r.ImageCode = "ubuntu-2604"
	if _, err := create(context.Background(), api, r); !errors.Is(err, instances.ErrIdempotencyMismatch) {
		t.Errorf("same key, another image: %v, want ErrIdempotencyMismatch", err)
	}
}

func TestUpdateNode(t *testing.T) {
	f := newVMFixture(t)
	account, actor := f.vmCustomer("ana@example.com", "founder-vms")
	if _, err := f.vm(account, actor, "web", "vm-small"); err != nil {
		t.Fatal(err)
	}
	admin := f.db.ConnAs(dbtest.RoleAdmin)
	ctx := context.Background()
	vcpu := 16
	before, after, err := instances.UpdateNode(ctx, admin, "node-01", instances.NodeSettings{CapacityVCPU: &vcpu})
	if err != nil || before.CapacityVCPU != 4 || after.CapacityVCPU != 16 || after.CapacityMemoryMB != 8192 || len(after.ServiceTypes) != 2 {
		t.Errorf("vcpu 16: %+v → %+v, %v", before, after, err)
	}
	if _, _, err := instances.UpdateNode(ctx, admin, "node-01",
		instances.NodeSettings{ServiceTypes: []catalog.ServiceType{catalog.PostgreSQL}}); !errors.Is(err, instances.ErrServiceTypeInUse) {
		t.Errorf("dropping vm with a VM on it: %v, want ErrServiceTypeInUse", err)
	}
	if _, _, err := instances.UpdateNode(ctx, admin, "node-01",
		instances.NodeSettings{ServiceTypes: []catalog.ServiceType{"gpu"}}); err == nil {
		t.Error("an unknown service type: accepted")
	}
	if _, _, err := instances.UpdateNode(ctx, admin, "nope", instances.NodeSettings{CapacityVCPU: &vcpu}); !errors.Is(err, instances.ErrNodeNotFound) {
		t.Errorf("unknown node: %v", err)
	}
}

func TestAllowanceShowsVMLimitsOnlyWithVMs(t *testing.T) {
	db := instances.Allowance(billing.Limits{Instances: 2, StorageGB: 10, Connections: 60}, instances.Usage{})
	if _, ok := db["vms"]; ok || len(db) != 3 {
		t.Errorf("databases only: %v", db)
	}
	vm := instances.Allowance(billing.Limits{Instances: 2, VMs: 2, VMStorageGB: 80, MemoryMB: 4096, VCPU: 4},
		instances.Usage{VMs: 1, VMStorageGB: 20, MemoryMB: 1024, VCPU: 1})
	if vm["vms"] != (instances.LimitView{Allowed: 2, Allocated: 1}) || vm["memory_mb"].Allocated != 1024 || len(vm) != 7 {
		t.Errorf("with VMs: %v", vm)
	}
}
