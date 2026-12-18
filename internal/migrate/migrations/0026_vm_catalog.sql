-- VMs in the catalog (Q29, #235): the `vm` service type, its flavors, the
-- images a VM can be created from, and which of them each node has ready.

-- A VM has its own memory, vCPUs and disk, and no connection limit.
ALTER TABLE flavors DROP CONSTRAINT flavors_service_type_check;
ALTER TABLE flavors ADD CONSTRAINT flavors_service_type_check CHECK (service_type IN ('postgresql', 'vm'));
ALTER TABLE flavors ADD CHECK (service_type <> 'vm' OR (max_connections IS NULL AND memory_mb IS NOT NULL AND vcpu IS NOT NULL));

ALTER TABLE infrastructure_nodes DROP CONSTRAINT infrastructure_nodes_service_types_check;
ALTER TABLE infrastructure_nodes ADD CONSTRAINT infrastructure_nodes_service_types_check
    CHECK (service_types <@ ARRAY['postgresql', 'vm']::text[] AND cardinality(service_types) > 0);

-- The images customers can choose. Rows come from
-- internal/catalog/images.json, synced by otter migrate; nobody else
-- writes them. Never deleted, only deactivated, so an instance's image
-- always names a row.
CREATE TABLE vm_images (
    code           text        PRIMARY KEY CHECK (code ~ '^[a-z][a-z0-9-]{1,31}$'),
    name           text        NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    -- The JailDeck image template a guest's disk is cloned from (JD-037).
    jaildeck_image text        NOT NULL CHECK (jaildeck_image ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$'),
    -- The user cloud-init gives the customer's SSH key to.
    login_user     text        NOT NULL CHECK (login_user ~ '^[a-z_][a-z0-9_-]{0,31}$'),
    active         boolean     NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- Two active images never name one template; a dropped image's may be reused.
CREATE UNIQUE INDEX vm_images_active_template ON vm_images (jaildeck_image) WHERE active;

GRANT SELECT ON vm_images TO otter_api, otter_worker;

-- The image templates each node's JailDeck has, as its worker last read
-- them. An image is offered only while a node that hosts VMs has it ready.
CREATE TABLE node_vm_images (
    node_id    uuid        NOT NULL REFERENCES infrastructure_nodes (id),
    image      text        NOT NULL,
    ready      boolean     NOT NULL,
    -- The image's disk: the smallest a guest cloned from it can have.
    size_bytes bigint      NOT NULL CHECK (size_bytes >= 0),
    seen_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (node_id, image)
);

ALTER TABLE node_vm_images ENABLE ROW LEVEL SECURITY;
CREATE POLICY control_plane ON node_vm_images TO otter_api, otter_admin USING (true) WITH CHECK (true);
CREATE POLICY own_node ON node_vm_images TO otter_worker
    USING (node_id = worker_node_id()) WITH CHECK (node_id = worker_node_id());

GRANT SELECT ON node_vm_images TO otter_api, otter_admin;
GRANT SELECT, INSERT, UPDATE, DELETE ON node_vm_images TO otter_worker;
