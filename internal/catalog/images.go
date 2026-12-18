package catalog

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Image is an operating system a VM can be created from: the platform's
// name for one of JailDeck's image templates (JD-037).
type Image struct {
	Code string `json:"code"`
	Name string `json:"name"`
	// JailDeckImage is the image template a guest's disk is cloned from.
	JailDeckImage string `json:"jaildeck_image"`
	// LoginUser is the user cloud-init gives the customer's SSH key to.
	LoginUser string `json:"login_user"`
}

// OfferedImage is an image a customer can choose now: active, and ready on
// a node that hosts VMs.
type OfferedImage struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	LoginUser string `json:"login_user"`
	// MinDiskGB is the smallest disk a VM from it can have: its image's,
	// rounded up, on the node where it is largest.
	MinDiskGB int `json:"min_disk_gb"`
	// JailDeckImage is the template, for placement; never shown.
	JailDeckImage string `json:"-"`
}

// images.json is the reviewed list of images (Q29): a change to it is a
// pull request. otter migrate syncs it into the vm_images table.
//
//go:embed images.json
var imagesFile []byte

// SeedImages returns the images in images.json, checked.
func SeedImages() ([]Image, error) {
	var f struct {
		Images []Image `json:"images"`
	}
	dec := json.NewDecoder(bytes.NewReader(imagesFile))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("images.json: %w", err)
	}
	if err := checkImages(f.Images); err != nil {
		return nil, fmt.Errorf("images.json: %w", err)
	}
	return f.Images, nil
}

var (
	jailDeckImagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	loginUserPattern     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// checkImages applies the rules the vm_images table also enforces.
func checkImages(is []Image) error {
	codes, templates := map[string]bool{}, map[string]bool{}
	for _, i := range is {
		switch {
		case !codePattern.MatchString(i.Code):
			return fmt.Errorf("image %q: code must be lowercase letters, digits and hyphens, 2–32 long", i.Code)
		case codes[i.Code]:
			return fmt.Errorf("image %s: listed twice", i.Code)
		case i.Name == "" || len(i.Name) > 64:
			return fmt.Errorf("image %s: name must be 1–64 bytes", i.Code)
		case !jailDeckImagePattern.MatchString(i.JailDeckImage):
			return fmt.Errorf("image %s: jaildeck_image %q is not an image name", i.Code, i.JailDeckImage)
		case templates[i.JailDeckImage]:
			return fmt.Errorf("image %s: jaildeck_image %s is another image's", i.Code, i.JailDeckImage)
		case !loginUserPattern.MatchString(i.LoginUser):
			return fmt.Errorf("image %s: login_user %q is not a user name", i.Code, i.LoginUser)
		}
		codes[i.Code], templates[i.JailDeckImage] = true, true
	}
	return nil
}

// SyncImages makes the vm_images table match is: it adds new images,
// updates those whose details changed, reactivates those listed again and
// deactivates those no longer listed. It never deletes a row. It returns
// what it changed, one line each, in one transaction.
func SyncImages(ctx context.Context, db DB, is []Image) ([]string, error) {
	if err := checkImages(is); err != nil {
		return nil, err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `LOCK TABLE vm_images IN EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT code, name, jaildeck_image, login_user, active FROM vm_images`)
	if err != nil {
		return nil, err
	}
	type stored struct {
		Image
		active bool
	}
	existing, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (stored, error) {
		var s stored
		return s, row.Scan(&s.Code, &s.Name, &s.JailDeckImage, &s.LoginUser, &s.active)
	})
	if err != nil {
		return nil, err
	}
	byCode := map[string]stored{}
	for _, s := range existing {
		byCode[s.Code] = s
	}
	// Deactivate first: only active images must name distinct templates,
	// so a template can move from a dropped image to a new one.
	listed := map[string]bool{}
	for _, i := range is {
		listed[i.Code] = true
	}
	var changes []string
	for _, s := range existing {
		if !listed[s.Code] {
			if s.active {
				changes = append(changes, "deactivated image "+s.Code)
			}
			if _, err := tx.Exec(ctx, `UPDATE vm_images SET active = false, updated_at = now() WHERE code = $1 AND active`, s.Code); err != nil {
				return nil, fmt.Errorf("deactivate image %s: %w", s.Code, err)
			}
		}
	}
	for _, i := range is {
		old, ok := byCode[i.Code]
		if !ok {
			if _, err := tx.Exec(ctx, `INSERT INTO vm_images (code, name, jaildeck_image, login_user) VALUES ($1, $2, $3, $4)`,
				i.Code, i.Name, i.JailDeckImage, i.LoginUser); err != nil {
				return nil, fmt.Errorf("add image %s: %w", i.Code, err)
			}
			changes = append(changes, "added image "+i.Code)
			continue
		}
		if old.Image == i && old.active {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE vm_images SET name = $2, jaildeck_image = $3, login_user = $4, active = true, updated_at = now() WHERE code = $1`,
			i.Code, i.Name, i.JailDeckImage, i.LoginUser); err != nil {
			return nil, fmt.Errorf("update image %s: %w", i.Code, err)
		}
		if !old.active {
			changes = append(changes, "reactivated image "+i.Code)
		} else {
			changes = append(changes, "updated image "+i.Code)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return changes, nil
}

// offeredImagesSQL is the images a VM can be created from now: active, and
// ready on an active node that hosts VMs.
const offeredImagesSQL = `
	SELECT i.code, i.name, i.login_user, ceil(max(n.size_bytes) / 1073741824.0)::int, i.jaildeck_image
	FROM vm_images i
	JOIN node_vm_images n ON n.image = i.jaildeck_image AND n.ready
	JOIN infrastructure_nodes node ON node.id = n.node_id
	WHERE i.active AND node.status = 'active' AND 'vm' = ANY (node.service_types)`

// OfferedImages lists the images a customer can choose now, by name.
func OfferedImages(ctx context.Context, db DB) ([]OfferedImage, error) {
	rows, err := db.Query(ctx, offeredImagesSQL+` GROUP BY i.code, i.name, i.login_user, i.jaildeck_image ORDER BY i.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (OfferedImage, error) {
		var o OfferedImage
		return o, row.Scan(&o.Code, &o.Name, &o.LoginUser, &o.MinDiskGB, &o.JailDeckImage)
	})
}

// ErrImageNotFound means no image with the code can be chosen now.
var ErrImageNotFound = errors.New("no such image; see the catalog for the ones you can choose")

// OfferedImageByCode returns the image with code, if a customer can choose
// it now.
func OfferedImageByCode(ctx context.Context, db Querier, code string) (OfferedImage, error) {
	var o OfferedImage
	err := db.QueryRow(ctx, offeredImagesSQL+` AND i.code = $1 GROUP BY i.code, i.name, i.login_user, i.jaildeck_image`, code).
		Scan(&o.Code, &o.Name, &o.LoginUser, &o.MinDiskGB, &o.JailDeckImage)
	if errors.Is(err, pgx.ErrNoRows) {
		return OfferedImage{}, ErrImageNotFound
	}
	if err != nil {
		return OfferedImage{}, fmt.Errorf("look up image: %w", err)
	}
	return o, nil
}

// NodeImage is one of JailDeck's image templates on this node.
type NodeImage struct {
	Name      string
	Ready     bool
	SizeBytes int64
}

// Execer is what RecordNodeImages needs: a connection, a pool or a
// transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// RecordNodeImages replaces what the platform knows of this node's image
// templates with is, in one statement. It runs as the node's worker, whose
// policy limits it to its own node's rows.
func RecordNodeImages(ctx context.Context, db Execer, is []NodeImage) error {
	names, ready, sizes := make([]string, len(is)), make([]bool, len(is)), make([]int64, len(is))
	for i, img := range is {
		names[i], ready[i], sizes[i] = img.Name, img.Ready, img.SizeBytes
	}
	_, err := db.Exec(ctx, `
		WITH got AS (
			SELECT * FROM unnest($1::text[], $2::bool[], $3::bigint[]) AS g (image, ready, size_bytes)
		), gone AS (
			DELETE FROM node_vm_images n WHERE n.node_id = worker_node_id()
			AND NOT EXISTS (SELECT 1 FROM got WHERE got.image = n.image)
		)
		INSERT INTO node_vm_images (node_id, image, ready, size_bytes)
		SELECT worker_node_id(), image, ready, size_bytes FROM got
		ON CONFLICT (node_id, image) DO UPDATE SET ready = excluded.ready, size_bytes = excluded.size_bytes, seen_at = now()`,
		names, ready, sizes)
	if err != nil {
		return fmt.Errorf("record node images: %w", err)
	}
	return nil
}
