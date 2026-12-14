// Package upgradecopy moves a project's tenant schema from the shared
// cluster onto a database of its own (Free / Pro → Pro+, later Team): the
// checks that decide whether a project can move, and the copy itself.
//
// Nothing in the gateway or the worker calls it yet (#685, PR 2 of the
// upgrade plan). The upgrade worker wires it in behind its freeze in a
// later change; until then UpgradeProjectWorker still fails every
// upgrade before touching the project.
//
// The pieces:
//
//   - CheckProject: the project's platform state (status, billing,
//     exports, other upgrades, handover). Platform tables, developer pool.
//   - Inspect: what is in the tenant schema (size, extensions, references
//     to shared-only roles and functions, legacy vault rows, changes to
//     the platform's system tables, objects that run with their owner's
//     rights). Read only.
//   - Copy: one REPEATABLE READ snapshot on the shared cluster; the
//     schema's DDL through pg_dump (that snapshot, system tables left
//     out: the dedicated bootstrap creates them) and pg_restore as the
//     instance owner; every table's rows through COPY in the same
//     snapshot; sequences; tenant migration markers; the function role
//     and the read-only lockdown; then Verify.
//   - Verify: rows per table and the schema's objects compared on both
//     sides. Any difference fails the copy.
//
// The source must stay frozen for the whole copy (the snapshot makes the
// copy consistent, not current). The target must be the project's new
// instance: Copy refuses a schema that already holds data unless it was
// left by an unfinished Copy of the same project.
package upgradecopy
