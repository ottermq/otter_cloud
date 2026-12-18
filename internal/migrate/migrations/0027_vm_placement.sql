-- VM quotas and placement (Q29, #236).

-- Plans grant VMs a count and a total disk of their own, beside the
-- database limits; memory and vCPUs, already there, are what VMs use. A
-- subscription copies them, as it copies the rest.
ALTER TABLE plans
    ADD COLUMN max_vms           integer NOT NULL DEFAULT 0 CHECK (max_vms >= 0),
    ADD COLUMN max_vm_storage_gb integer NOT NULL DEFAULT 0 CHECK (max_vm_storage_gb >= 0);
ALTER TABLE subscriptions
    ADD COLUMN max_vms           integer NOT NULL DEFAULT 0 CHECK (max_vms >= 0),
    ADD COLUMN max_vm_storage_gb integer NOT NULL DEFAULT 0 CHECK (max_vm_storage_gb >= 0);

-- A VM is an instance on a node, in no cluster, made from an image, with
-- the customer's SSH key; its allocation is memory, vCPUs and a disk.
ALTER TABLE instances DROP CONSTRAINT instances_service_type_check;
ALTER TABLE instances ADD CONSTRAINT instances_service_type_check CHECK (service_type IN ('postgresql', 'vm'));
ALTER TABLE instances
    ADD COLUMN image_code     text REFERENCES vm_images (code),
    -- A public key, OpenSSH's one-line form; never a private one.
    ADD COLUMN ssh_public_key text CHECK (length(ssh_public_key) BETWEEN 1 AND 4096),
    ADD CHECK (service_type <> 'vm' OR (cluster_id IS NULL AND max_connections IS NULL AND memory_mb IS NOT NULL
        AND vcpu IS NOT NULL AND image_code IS NOT NULL AND ssh_public_key IS NOT NULL));

-- What placement sums for a node's VMs.
CREATE INDEX instances_node_vms ON instances (node_id) WHERE service_type = 'vm' AND status <> 'deleted';

-- The operator changes which service types a node hosts, and its
-- capacities (otter admin node set).
GRANT UPDATE (service_types, capacity_memory_mb, capacity_vcpu, capacity_storage_gb) ON infrastructure_nodes TO otter_admin;
