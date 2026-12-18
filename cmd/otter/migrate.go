package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/ottermq/otter_cloud/internal/billing"
	"github.com/ottermq/otter_cloud/internal/catalog"
	"github.com/ottermq/otter_cloud/internal/config"
	"github.com/ottermq/otter_cloud/internal/migrate"
	"github.com/ottermq/otter_cloud/internal/platformdb"
)

// migrateTimeout bounds a whole run. Migrations are small; one that takes
// longer than this is waiting on a lock and should be looked at.
const migrateTimeout = 5 * time.Minute

func runMigrate(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("migrate", "Apply the platform database's migrations and sync flavors and plans, as otter_migrator", stderr)
	status := fs.Bool("status", false, "list migrations and whether each is applied; change nothing")
	if code, done := parse(fs, args); done {
		return code
	}
	cfg, ok := loadConfig("migrate", config.Needs{Database: true}, stderr)
	if !ok {
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), migrateTimeout)
	defer cancel()

	ms, err := migrate.Migrations()
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	flavors, err := catalog.Seed()
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	images, err := catalog.SeedImages()
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	plans, err := billing.Seed()
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	conn, err := platformdb.Connect(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	defer conn.Close(context.Background())

	if *status {
		list, err := migrate.List(ctx, conn, ms)
		for _, s := range list {
			state := "pending"
			if s.AppliedAt != nil {
				state = "applied " + s.AppliedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%04d_%s  %s\n", s.Version, s.Name, state)
		}
		if err != nil {
			fmt.Fprintf(stderr, "otter migrate: %v\n", err)
			return 1
		}
		return 0
	}

	done, err := migrate.Apply(ctx, conn, ms)
	for _, m := range done {
		fmt.Fprintf(stdout, "applied %04d_%s\n", m.Version, m.Name)
	}
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: %v\n", err)
		return 1
	}
	// Flavors, images and plans are reviewed config shipped with the binary, so
	// they are synced on every run, after the schema they need.
	flavorChanges, err := catalog.Sync(ctx, conn, flavors)
	for _, c := range flavorChanges {
		fmt.Fprintln(stdout, c)
	}
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: catalog: %v\n", err)
		return 1
	}
	imageChanges, err := catalog.SyncImages(ctx, conn, images)
	for _, c := range imageChanges {
		fmt.Fprintln(stdout, c)
	}
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: images: %v\n", err)
		return 1
	}
	planChanges, err := billing.SyncPlans(ctx, conn, plans)
	for _, c := range planChanges {
		fmt.Fprintln(stdout, c)
	}
	if err != nil {
		fmt.Fprintf(stderr, "otter migrate: plans: %v\n", err)
		return 1
	}
	if len(done) == 0 && len(flavorChanges) == 0 && len(imageChanges) == 0 && len(planChanges) == 0 {
		fmt.Fprintln(stdout, "up to date")
	}
	return 0
}
