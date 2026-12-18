package instances

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/ottermq/otter_cloud/internal/catalog"
)

// Errors a VM's create can give a customer; their text is safe to show.
var (
	ErrInvalidSSHKey = errors.New("an SSH key is one public key in OpenSSH's one-line form: ssh-ed25519, ecdsa-sha2-nistp256/384/521, or ssh-rsa of at least 3072 bits")
	ErrImageTooBig   = errors.New("this image needs a bigger disk than this flavor has; choose a bigger flavor")
	ErrNoVMCapacity  = errors.New("there is no room for a new VM right now; try again later")
)

// minRSABits is the smallest RSA key a VM accepts.
const minRSABits = 3072

// NormalizeSSHKey checks that s is one public key of a type a VM accepts
// and returns it as type and key alone: a comment, options or a second
// line are dropped or refused, so nothing but the key reaches cloud-init.
func NormalizeSSHKey(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 4096 || strings.ContainsAny(s, "\r\n") {
		return "", ErrInvalidSSHKey
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil || len(options) > 0 || len(rest) > 0 {
		return "", ErrInvalidSSHKey
	}
	switch pub.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
	case ssh.KeyAlgoRSA:
		ck, ok := pub.(ssh.CryptoPublicKey)
		if !ok {
			return "", ErrInvalidSSHKey
		}
		k, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || k.N.BitLen() < minRSABits {
			return "", ErrInvalidSSHKey
		}
	default:
		return "", ErrInvalidSSHKey
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), nil
}

// VMAllocation is what one VM holds on its node, from its flavor.
type VMAllocation struct {
	MemoryMB  int
	VCPU      int
	StorageGB int
}

// nodeUsage is a node's configured capacity and what is placed on it: its
// clusters' memory and storage, which they reserve whatever they hold, and
// every VM that isn't deleted, failed ones included, because they may
// still hold a disk.
type nodeUsage struct {
	ID                string
	Name              string
	CapacityMemoryMB  int
	CapacityVCPU      int
	CapacityStorageGB int
	UsedMemoryMB      int
	UsedVCPU          int
	UsedStorageGB     int
}

func (u nodeUsage) fits(a VMAllocation) bool {
	return u.UsedMemoryMB+a.MemoryMB <= u.CapacityMemoryMB &&
		u.UsedVCPU+a.VCPU <= u.CapacityVCPU &&
		u.UsedStorageGB+a.StorageGB <= u.CapacityStorageGB
}

// pickNode is the placement rule for a VM (architecture.md §6.3): among
// the nodes it fits on, the one with the most free memory after the
// allocation; ties go to the lowest id. Nothing is overcommitted: each
// vCPU is pinned to a host CPU (JD-041), and memory and disk are the
// guest's own.
func pickNode(ns []nodeUsage, a VMAllocation) (nodeUsage, bool) {
	var (
		best  nodeUsage
		found bool
	)
	for _, n := range ns {
		if !n.fits(a) {
			continue
		}
		free := n.CapacityMemoryMB - n.UsedMemoryMB
		bestFree := best.CapacityMemoryMB - best.UsedMemoryMB
		if !found || free > bestFree || free == bestFree && n.ID < best.ID {
			best, found = n, true
		}
	}
	return best, found
}

// placeVM chooses a node for a VM of allocation a from the image template
// named template, inside the create transaction. A node is eligible when
// it is active, hosts VMs and has the image ready. An account's VMs share
// its network, which lives on one node, so once the account has a VM only
// that node is eligible. It locks every eligible node first, in id order,
// as placeShared locks clusters.
func placeVM(ctx context.Context, db DB, accountID, template string, a VMAllocation) (nodeUsage, bool, error) {
	rows, err := db.Query(ctx, `
		SELECT n.id, n.name, n.capacity_memory_mb, n.capacity_vcpu, n.capacity_storage_gb
		FROM infrastructure_nodes n
		WHERE n.status = 'active' AND 'vm' = ANY (n.service_types)
		AND EXISTS (SELECT FROM node_vm_images i WHERE i.node_id = n.id AND i.image = $2 AND i.ready)
		AND (NOT EXISTS (SELECT FROM instances v WHERE v.account_id = $1 AND v.service_type = 'vm' AND v.status <> 'deleted')
			OR n.id IN (SELECT v.node_id FROM instances v WHERE v.account_id = $1 AND v.service_type = 'vm' AND v.status <> 'deleted'))
		ORDER BY n.id`, accountID, template)
	if err != nil {
		return nodeUsage{}, false, fmt.Errorf("list nodes: %w", err)
	}
	var eligible []nodeUsage
	for rows.Next() {
		var n nodeUsage
		if err := rows.Scan(&n.ID, &n.Name, &n.CapacityMemoryMB, &n.CapacityVCPU, &n.CapacityStorageGB); err != nil {
			rows.Close()
			return nodeUsage{}, false, fmt.Errorf("list nodes: %w", err)
		}
		eligible = append(eligible, n)
	}
	if err := rows.Err(); err != nil {
		return nodeUsage{}, false, fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range eligible {
		if _, err := db.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int4, hashtext($2))`, nodeLockClass, n.ID); err != nil {
			return nodeUsage{}, false, fmt.Errorf("lock node %s: %w", n.Name, err)
		}
	}
	for i := range eligible {
		n := &eligible[i]
		if err := db.QueryRow(ctx, `
			SELECT
				coalesce((SELECT sum(memory_mb) FROM clusters WHERE node_id = $1), 0)
					+ coalesce((SELECT sum(memory_mb) FROM instances WHERE node_id = $1 AND service_type = 'vm' AND status <> 'deleted'), 0),
				coalesce((SELECT sum(vcpu) FROM instances WHERE node_id = $1 AND service_type = 'vm' AND status <> 'deleted'), 0),
				coalesce((SELECT sum(capacity_storage_gb) FROM clusters WHERE node_id = $1), 0)
					+ coalesce((SELECT sum(storage_gb) FROM instances WHERE node_id = $1 AND service_type = 'vm' AND status <> 'deleted'), 0)`,
			n.ID).Scan(&n.UsedMemoryMB, &n.UsedVCPU, &n.UsedStorageGB); err != nil {
			return nodeUsage{}, false, fmt.Errorf("sum node %s: %w", n.Name, err)
		}
	}
	n, ok := pickNode(eligible, a)
	return n, ok, nil
}

// nodeLockClass is the first key of a node's advisory lock, beside the
// clusters' (clusterLockClass).
const nodeLockClass = 0x6f74_6302 // "otc" 2

// createVM places a VM on a node and records it, with its create
// operation, once Create has checked everything else.
func createVM(ctx context.Context, tx pgx.Tx, r CreateRequest, f catalog.Flavor, image catalog.OfferedImage,
	sshKey, infraName string) (Created, error) {
	alloc := VMAllocation{MemoryMB: *f.MemoryMB, VCPU: *f.VCPU, StorageGB: f.StorageGB}
	node, ok, err := placeVM(ctx, tx, r.AccountID, image.JailDeckImage, alloc)
	if err != nil {
		return Created{}, err
	}
	if !ok {
		return Created{}, ErrNoVMCapacity
	}
	code := image.Code
	in := Instance{AccountID: r.AccountID, Name: r.Name, ServiceType: catalog.VM, FlavorCode: f.Code,
		StorageGB: f.StorageGB, NodeID: node.ID, InfraName: infraName, ImageCode: &code}
	err = tx.QueryRow(ctx, `
		INSERT INTO instances (account_id, name, service_type, flavor_code, storage_gb, memory_mb, vcpu,
			node_id, infra_name, image_code, ssh_public_key)
		VALUES ($1, $2, 'vm', $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, desired_state, status, health, created_at`,
		in.AccountID, in.Name, in.FlavorCode, in.StorageGB, alloc.MemoryMB, alloc.VCPU,
		in.NodeID, in.InfraName, code, sshKey).
		Scan(&in.ID, &in.DesiredState, &in.Status, &in.Health, &in.CreatedAt)
	if err != nil {
		return Created{}, fmt.Errorf("insert instance: %w", err)
	}
	op := Operation{InstanceID: in.ID, Kind: "create"}
	err = tx.QueryRow(ctx, `
		INSERT INTO operations (instance_id, account_id, node_id, kind, requested_by, idempotency_key)
		VALUES ($1, $2, $3, 'create', $4, NULLIF($5, ''))
		RETURNING id, status, created_at`,
		in.ID, in.AccountID, in.NodeID, r.RequestedBy, r.IdempotencyKey).
		Scan(&op.ID, &op.Status, &op.CreatedAt)
	if err != nil {
		return Created{}, fmt.Errorf("insert operation: %w", err)
	}
	return Created{Instance: in, Operation: op}, nil
}
