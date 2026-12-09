// Run mongosh against the Tests database. Re-running the same migration is safe.
// Existing catalog and attempt documents use the ordinary-test defaults.
db.tests_catalog_v1.createIndex(
  { organization_id: 1, "placements.division_id": 1, direction_id: 1, created_at: -1, _id: -1 },
  { name: "multitest_source_catalog_v1", partialFilterExpression: { is_archived: false } }
);
