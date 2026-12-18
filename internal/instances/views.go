package instances

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ottermq/otter_cloud/internal/billing"
)

// InstanceView is an instance as its owner sees it (portals.md §1): status
// and health apart, a reason as a code and a message, the allocation, and
// connection details once it runs. No cluster, node or tenant address.
type InstanceView struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	ServiceType  string          `json:"service_type"`
	Flavor       string          `json:"flavor"`
	Status       string          `json:"status"`
	Health       string          `json:"health"`
	DesiredState string          `json:"desired_state"`
	Reason       string          `json:"reason,omitempty"`
	Message      string          `json:"message,omitempty"`
	Allocation   AllocationView  `json:"allocation"`
	Connection   *ConnectionView `json:"connection"` // null until it runs
	Operation    *OperationView  `json:"operation"`  // the one in flight, or null
	Storage      StorageView     `json:"storage"`
	ExpiresAt    *time.Time      `json:"expires_at"`
	Ephemeral    bool            `json:"ephemeral"`
	CreatedAt    time.Time       `json:"created_at"`
}

// AllocationView is what the instance holds of the account's quota.
type AllocationView struct {
	StorageGB      int  `json:"storage_gb"`
	MaxConnections *int `json:"max_connections,omitempty"`
}

// StorageView is how much of its allocation the database uses (Q27, #99):
// its size once the worker has measured it, and its step: ok, warning
// (80 %), read_only (100 %), blocked (120 %).
type StorageView struct {
	UsedBytes      *int64     `json:"used_bytes"`
	AllocatedBytes int64      `json:"allocated_bytes"`
	MeasuredAt     *time.Time `json:"measured_at"`
	State          string     `json:"state"`
}

// ConnectionView is how to reach a running database. The password is not
// here: it was shown once, at creation (#54).
type ConnectionView struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	TLS      string `json:"tls"` // always "required"
}

// instanceViewQuery selects the view's columns, with the instance's
// in-flight operation if it has one, for an instances table called i. The
// reason is the one recorded, else the storage step's (#99), else expired
// for a stopped instance past its expiry (#100): the step and the expiry
// explain the status, and nothing records them as a reason.
const instanceViewQuery = `
	SELECT i.id, i.name, i.service_type, i.flavor_code, i.status, i.health, i.desired_state,
		coalesce(i.reason,
			CASE i.storage_state WHEN 'blocked' THEN 'storage_blocked' WHEN 'read_only' THEN 'over_storage_quota' END,
			CASE WHEN i.status = 'stopped' AND i.expires_at <= now() THEN 'expired' END, ''),
		i.storage_gb, i.max_connections, i.infra_name, coalesce(i.endpoint_host, ''), coalesce(i.endpoint_port, 0),
		i.storage_used_bytes, i.storage_measured_at, i.storage_state,
		i.expires_at, i.ephemeral, i.created_at,
		o.id, o.kind, o.status, coalesce(o.reason, ''), o.requested_by, o.created_at, o.finished_at
	FROM instances i
	LEFT JOIN operations o ON o.instance_id = i.id AND o.status IN ('pending', 'running')`

func scanInstanceView(row pgx.CollectableRow) (InstanceView, error) {
	var (
		v              InstanceView
		infra, host    string
		port           int
		opID, kind, st *string
		reason, by     *string
		opAt           *time.Time
		opFinished     *time.Time
	)
	err := row.Scan(&v.ID, &v.Name, &v.ServiceType, &v.Flavor, &v.Status, &v.Health, &v.DesiredState, &v.Reason,
		&v.Allocation.StorageGB, &v.Allocation.MaxConnections, &infra, &host, &port,
		&v.Storage.UsedBytes, &v.Storage.MeasuredAt, &v.Storage.State, &v.ExpiresAt, &v.Ephemeral, &v.CreatedAt,
		&opID, &kind, &st, &reason, &by, &opAt, &opFinished)
	if err != nil {
		return InstanceView{}, err
	}
	v.Message = ReasonMessage(v.Reason)
	v.Storage.AllocatedBytes = int64(v.Allocation.StorageGB) * GiB
	if v.Storage.MeasuredAt != nil {
		t := v.Storage.MeasuredAt.UTC()
		v.Storage.MeasuredAt = &t
	}
	v.CreatedAt = v.CreatedAt.UTC()
	if v.ExpiresAt != nil {
		t := v.ExpiresAt.UTC()
		v.ExpiresAt = &t
	}
	if v.Status == "running" && host != "" {
		v.Connection = &ConnectionView{Host: host, Port: port, Database: infra, User: infra, TLS: "required"}
	}
	if opID != nil {
		v.Operation = &OperationView{ID: *opID, InstanceID: v.ID, Kind: *kind, Status: *st, Reason: *reason,
			Message: ReasonMessage(*reason), RequestedBy: requester(*by), CreatedAt: opAt.UTC(), FinishedAt: opFinished}
	}
	return v, nil
}

// ListInstances lists the account's instances that aren't deleted, oldest
// first.
func ListInstances(ctx context.Context, db DB, accountID string) ([]InstanceView, error) {
	rows, err := db.Query(ctx, instanceViewQuery+`
		WHERE i.account_id = $1 AND i.status <> 'deleted' ORDER BY i.created_at, i.id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanInstanceView)
}

// InstanceByID returns the account's instance with id, deleted or not.
func InstanceByID(ctx context.Context, db DB, accountID, id string) (InstanceView, error) {
	if !isUUID(id) {
		return InstanceView{}, ErrNotFound
	}
	rows, err := db.Query(ctx, instanceViewQuery+` WHERE i.id = $1 AND i.account_id = $2`, id, accountID)
	if err != nil {
		return InstanceView{}, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, scanInstanceView)
	if errors.Is(err, pgx.ErrNoRows) {
		return InstanceView{}, ErrNotFound
	}
	return v, err
}

// Errors from Delete.
var (
	ErrConfirmMismatch = errors.New("type the database's name to confirm deleting it")
	ErrBusy            = errors.New("something is already happening to this database; wait for it to finish")
	ErrAlreadyDeleted  = errors.New("this database is already deleted or being deleted")
)

// Delete records the intent to delete the account's instance id and queues
// its delete operation. confirm must be the instance's name (security.md
// R12). One operation runs at a time per instance, so a database still
// being created can't be deleted until the create ends. Run it in a
// transaction with the audit event.
func Delete(ctx context.Context, tx pgx.Tx, accountID, id, confirm, requestedBy string) (InstanceView, OperationView, error) {
	if !isUUID(id) {
		return InstanceView{}, OperationView{}, ErrNotFound
	}
	var name, desired, status, nodeID string
	err := tx.QueryRow(ctx, `SELECT name, desired_state, status, node_id FROM instances
		WHERE id = $1 AND account_id = $2 FOR UPDATE`, id, accountID).Scan(&name, &desired, &status, &nodeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return InstanceView{}, OperationView{}, ErrNotFound
	}
	if err != nil {
		return InstanceView{}, OperationView{}, fmt.Errorf("lock instance: %w", err)
	}
	if confirm != name {
		return InstanceView{}, OperationView{}, ErrConfirmMismatch
	}
	if desired == "deleted" || status == "deleting" || status == "deleted" {
		return InstanceView{}, OperationView{}, ErrAlreadyDeleted
	}
	var opID string
	err = tx.QueryRow(ctx, `
		INSERT INTO operations (instance_id, account_id, node_id, kind, requested_by)
		VALUES ($1, $2, $3, 'delete', $4) RETURNING id`, id, accountID, nodeID, requestedBy).Scan(&opID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "operations_one_in_flight" {
		return InstanceView{}, OperationView{}, ErrBusy
	}
	if err != nil {
		return InstanceView{}, OperationView{}, fmt.Errorf("queue delete: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE instances SET desired_state = 'deleted' WHERE id = $1`, id); err != nil {
		return InstanceView{}, OperationView{}, fmt.Errorf("record intent: %w", err)
	}
	v, err := InstanceByID(ctx, tx, accountID, id)
	if err != nil {
		return InstanceView{}, OperationView{}, err
	}
	op, err := OperationByID(ctx, tx, accountID, opID)
	return v, op, err
}

// Usage is what an account's instances hold: every instance that isn't
// deleted, failed ones included. The quota check and the subscription page
// both use it, so they can't disagree. Instances, StorageGB and
// Connections are its databases'; the rest its VMs' (billing.Limits).
type Usage struct {
	Instances   int
	StorageGB   int
	Connections int
	MemoryMB    int
	VCPU        int
	VMs         int
	VMStorageGB int
}

// AccountUsage sums the account's allocations.
func AccountUsage(ctx context.Context, db DB, accountID string) (Usage, error) {
	var u Usage
	err := db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE service_type = 'postgresql'),
			coalesce(sum(storage_gb) FILTER (WHERE service_type = 'postgresql'), 0),
			coalesce(sum(max_connections), 0), coalesce(sum(memory_mb), 0), coalesce(sum(vcpu), 0),
			count(*) FILTER (WHERE service_type = 'vm'),
			coalesce(sum(storage_gb) FILTER (WHERE service_type = 'vm'), 0)
		FROM instances WHERE account_id = $1 AND status <> 'deleted'`, accountID).
		Scan(&u.Instances, &u.StorageGB, &u.Connections, &u.MemoryMB, &u.VCPU, &u.VMs, &u.VMStorageGB)
	if err != nil {
		return Usage{}, fmt.Errorf("sum the account's instances: %w", err)
	}
	return u, nil
}

// LimitView is one limit of the account's subscription with what is
// allocated against it.
type LimitView struct {
	Allowed   int `json:"allowed"`
	Allocated int `json:"allocated"`
}

// Allowance pairs each limit with the account's usage, keyed as
// QuotaError names limits. The VM limits appear only when the plan allows
// VMs.
func Allowance(l billing.Limits, u Usage) map[string]LimitView {
	m := map[string]LimitView{
		"instances":   {l.Instances, u.Instances},
		"storage_gb":  {l.StorageGB, u.StorageGB},
		"connections": {l.Connections, u.Connections},
	}
	if l.VMs > 0 {
		m["vms"] = LimitView{l.VMs, u.VMs}
		m["vm_storage_gb"] = LimitView{l.VMStorageGB, u.VMStorageGB}
		m["memory_mb"] = LimitView{l.MemoryMB, u.MemoryMB}
		m["vcpu"] = LimitView{l.VCPU, u.VCPU}
	}
	return m
}
