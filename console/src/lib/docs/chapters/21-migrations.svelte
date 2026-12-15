		<section id="migrations" class="scroll-mt-20">
			<h2 class="text-2xl font-bold text-gray-900 mb-1">21. Schema Migrations</h2>
			<p class="text-sm italic text-gray-500 mb-4">Alex wants schema changes that are versioned, reviewable, and repeatable across environments.</p>

			<div class="space-y-4">
				<p class="text-sm text-gray-700 leading-relaxed">
					Migrations are versioned SQL files in your project's <code class="bg-gray-100 rounded px-1">migrations/</code> directory, applied in order against your project's database schema. The platform records what has been applied, so <code class="bg-gray-100 rounded px-1">migrations up</code> only runs what's pending — re-running it is always safe, locally or in CI. Use migrations for anything the table editor doesn't cover: composite unique constraints, CHECK constraints, partial indexes, triggers, backfills.
				</p>

				<h3 class="text-lg font-semibold text-gray-900">The workflow</h3>
				<div class="rounded-lg bg-gray-900 px-4 py-3 font-mono text-xs text-green-400 space-y-0.5">
					<div class="text-gray-500"># 1. Create the next numbered migration file</div>
					<div>eurobase migrations new create_listings</div>
					<div class="mt-2 text-gray-500"># 2. Write your SQL in migrations/0001_create_listings.sql, then apply</div>
					<div>eurobase migrations up</div>
					<div class="mt-2 text-gray-500"># 3. See what's applied vs pending</div>
					<div>eurobase migrations status</div>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">A realistic example</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					<code class="bg-gray-100 rounded px-1">migrations/0001_create_listings.sql</code> — a table with a composite natural key, a CHECK constraint, a partial index, and an RLS policy:
				</p>
				<div class="rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto">
					<pre>CREATE TABLE listings (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid NOT NULL,
    source      text NOT NULL,
    source_id   text NOT NULL,
    status      text NOT NULL DEFAULT 'active'
                CHECK (status IN ('active', 'expired', 'flagged')),
    price       numeric(8,2),
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, source_id)          -- composite natural key: no dupes per source
);

CREATE INDEX idx_listings_active
    ON listings (user_id, created_at)
    WHERE status = 'active';            -- partial index: hot rows only

ALTER TABLE listings ENABLE ROW LEVEL SECURITY;
CREATE POLICY listings_owner ON listings
    USING (public.is_service_role() OR user_id = public.current_end_user_id())
    WITH CHECK (public.is_service_role() OR user_id = public.current_end_user_id());</pre>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">How it executes</h3>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li>Each migration runs in <strong>one transaction</strong> — if any statement fails, nothing from that file is applied.</li>
					<li>It runs inside <strong>your project schema</strong>: use unqualified table names. Multi-statement files are expected.</li>
					<li>It runs as <strong>your project&rsquo;s owner role</strong>, which owns the tables you create, so their RLS policies don&rsquo;t limit the migration itself (a backfill sees every row). A migration has no end user and isn&rsquo;t the service role: <code class="bg-gray-100 rounded px-1">public.is_service_role()</code> isn&rsquo;t true and <code class="bg-gray-100 rounded px-1">public.current_end_user_id()</code> is NULL. Use them in policy definitions, which are checked later on each request, not to make decisions inside the migration. Leave the platform-managed tables (<code class="bg-gray-100 rounded px-1">users</code> and the others) alone in migrations: reference them with foreign keys, but don&rsquo;t read or change their rows.</li>
					<li>A migration request must finish within <strong>30 seconds</strong>. Split long backfills into several migrations.</li>
					<li>Applied versions are recorded with a checksum. Re-applying an identical file is a no-op; <strong>editing an already-applied file is rejected</strong> — add a new version instead.</li>
					<li>There are no down migrations — to undo something, write a new forward migration. For a risky change, write and review that rollback migration before you apply the change.</li>
					<li>Concurrent runs are serialized per project, so two CI jobs can't race each other.</li>
					<li>On Team, migrations run on your project&rsquo;s dedicated database, the same way.</li>
				</ul>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Verifying a policy change</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					A migration returns no query results, and catalog queries aren&rsquo;t supported for your SQL, so verify around it:
				</p>
				<ol class="list-decimal pl-5 text-sm text-gray-700 space-y-1 mt-2">
					<li><strong>Rehearse</strong> on a fresh test project: apply your existing migrations (schema only, no data), then the change, then its rollback.</li>
					<li><strong>Before:</strong> save the policies of the affected tables (<code class="bg-gray-100 rounded px-1">GET .../schema/tables/&lt;table&gt;/policies</code>) and the definitions of the functions involved (<code class="bg-gray-100 rounded px-1">GET .../schema/functions/&lt;name&gt;</code>).</li>
					<li><strong>Apply</strong> the migration, fetch the same data again and compare.</li>
					<li><strong>Test behaviour</strong> with real callers: a test user&rsquo;s session, the public key alone, and your server&rsquo;s secret key. Each call should be allowed or refused as intended (see <a href="/docs/rls" class="text-eurobase-600 hover:underline">Row-Level Security</a>).</li>
				</ol>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Running migrations in CI</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Authenticate with a Personal Access Token (Account &rarr; Tokens) stored as a CI secret. Example GitHub Actions step:
				</p>
				<div class="rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto">
					<pre>- name: Apply database migrations
  run: |
    brew install stgime/tap/eurobase   # or download the binary
    eurobase login --token "$EUROBASE_PAT"
    eurobase switch my-project
    eurobase migrations up
  env:
    EUROBASE_PAT: $&#123;&#123; secrets.EUROBASE_PAT &#125;&#125;</pre>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Spin up a test project from your schema (no data)</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Because migrations are plain SQL files you can apply to any project, they&rsquo;re the simplest way to stand up a test or staging project with your schema but none of your production data. Create an empty project, point the CLI at it, and apply your migrations:
				</p>
				<div class="rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto">
					<pre>eurobase projects create floorball-test
eurobase switch floorball-test
eurobase migrations up</pre>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed">
					You get the tables, foreign keys, CHECK constraints, RLS policies and functions &mdash; with no rows copied. There&rsquo;s no one-click &ldquo;schema-only export&rdquo; yet; on Pro+, Team and Legal Team you can alternatively run <code class="bg-gray-100 rounded px-1">pg_dump --schema-only</code> over your <a href="/docs/connect-db" class="text-eurobase-600 hover:underline">direct connection</a> and load it into the new project.
				</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Applying migrations over the API</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					The CLI calls a plain HTTP API, which you can use directly (for example from CI) with a personal access token &mdash; ideally one scoped to the project, with the Developer role. Each request applies one migration in a single transaction: all of it or nothing.
				</p>
				<div class="mt-2 rounded-lg bg-gray-900 p-4 font-mono text-sm text-gray-100 overflow-x-auto">
					<div>curl -X POST https://api.eurobase.app/platform/projects/$PROJECT_ID/migrations \</div>
					<div>&nbsp;&nbsp;-H "Authorization: Bearer $EUROBASE_PAT" -H "Content-Type: application/json" \</div>
					<div>&nbsp;&nbsp;-d '&#123;"version": 1, "name": "create_listings", "sql": "create table listings (...)"&#125;'</div>
				</div>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<code class="bg-gray-100 rounded px-1">GET</code> on the same path lists the versions already applied (with their checksums), so a script can skip what&rsquo;s done, as <code class="bg-gray-100 rounded px-1">eurobase migrations up</code> does. Sending an applied version again with the same SQL changes nothing; with different SQL it answers 409 &mdash; give the change a new version instead of editing an applied migration.
				</p>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<strong>Checking the schema first.</strong> <code class="bg-gray-100 rounded px-1">GET /platform/projects/$PROJECT_ID/schema</code> lists your tables with their columns, keys, indexes, triggers (with their <code class="bg-gray-100 rounded px-1">enabled</code> state: <code class="bg-gray-100 rounded px-1">enabled</code> or <code class="bg-gray-100 rounded px-1">always</code> fire for your app's writes, <code class="bg-gray-100 rounded px-1">disabled</code> and <code class="bg-gray-100 rounded px-1">replica</code> don't) and whether RLS is on (with the Developer role, the platform-managed tables too), and <code class="bg-gray-100 rounded px-1">GET .../schema/functions</code> lists your SQL and PL/pgSQL functions (<code class="bg-gray-100 rounded px-1">.../schema/functions/triggers</code> lists trigger functions). <code class="bg-gray-100 rounded px-1">GET .../schema/objects</code> lists views (and whether they use <code class="bg-gray-100 rounded px-1">security_invoker</code>), materialized views, sequences and types (enums with their values, composite types, domains, ranges with their multirange type, and types declared with <code class="bg-gray-100 rounded px-1">CREATE TYPE name;</code> but not yet defined). The safest conflict check is the migration itself: use plain <code class="bg-gray-100 rounded px-1">CREATE</code> without <code class="bg-gray-100 rounded px-1">IF NOT EXISTS</code>, so any name that already exists fails the migration and nothing is applied. (A <code class="bg-gray-100 rounded px-1">CREATE FUNCTION</code> with different arguments adds an overload instead of failing.) The sample <code class="bg-gray-100 rounded px-1">todos</code> table is yours to keep or drop; a migration that doesn&rsquo;t touch it can ignore it. Its policy lets everyone read and write it, so drop it or tighten it before going live.
				</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">What migration SQL can't do (and why)</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Migrations run with your project's developer credentials (PAT or console session) — <strong>never with API keys</strong>: a leaked server key must not be able to alter your schema. Each migration executes under a database role scoped to <em>only your project's schema</em>, so it physically cannot read or write another project or the platform's own tables — that boundary is enforced by Postgres, not just by validation. On top of that, the platform rejects operations that try to reach outside your project before they run:
				</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li>References to other schemas (<code class="bg-gray-100 rounded px-1">public.*</code>, <code class="bg-gray-100 rounded px-1">pg_catalog</code>, other tenants). Exception: the RLS helpers <code class="bg-gray-100 rounded px-1">public.is_service_role()</code> and <code class="bg-gray-100 rounded px-1">public.current_end_user_id()</code>. For UUID defaults use the built-in <code class="bg-gray-100 rounded px-1">gen_random_uuid()</code> (<code class="bg-gray-100 rounded px-1">uuid_generate_v4()</code> isn&rsquo;t available).</li>
					<li>PostgreSQL system catalog objects &mdash; any <code class="bg-gray-100 rounded px-1">pg_</code>-prefixed name such as <code class="bg-gray-100 rounded px-1">pg_class</code> or <code class="bg-gray-100 rounded px-1">pg_policies</code>, qualified or not (a few harmless functions such as <code class="bg-gray-100 rounded px-1">pg_typeof</code> are allowed). Your own tables and columns can&rsquo;t start with <code class="bg-gray-100 rounded px-1">pg_</code> either. Same rule as the SQL editor; to inspect your schema, use the schema endpoints in <a href="/docs/rls" class="text-eurobase-600 hover:underline">Row-Level Security</a>.</li>
					<li><code class="bg-gray-100 rounded px-1">GRANT</code>/<code class="bg-gray-100 rounded px-1">REVOKE</code>, <code class="bg-gray-100 rounded px-1">SET ROLE</code>/<code class="bg-gray-100 rounded px-1">search_path</code>, <code class="bg-gray-100 rounded px-1">set_config</code>, <code class="bg-gray-100 rounded px-1">ALTER DEFAULT PRIVILEGES</code>, <code class="bg-gray-100 rounded px-1">OWNER TO</code> — access control belongs to the platform (same rules as the SQL editor).</li>
					<li>Transaction control (<code class="bg-gray-100 rounded px-1">COMMIT</code>, <code class="bg-gray-100 rounded px-1">BEGIN</code>) — your file already runs in a transaction.</li>
					<li><code class="bg-gray-100 rounded px-1">SECURITY DEFINER</code> functions, rules (<code class="bg-gray-100 rounded px-1">CREATE RULE</code>), <code class="bg-gray-100 rounded px-1">COPY</code>.</li>
					<li>Creating, changing or removing extensions (<code class="bg-gray-100 rounded px-1">CREATE</code> / <code class="bg-gray-100 rounded px-1">ALTER</code> / <code class="bg-gray-100 rounded px-1">DROP EXTENSION</code>): extensions belong to the whole database, not to one project. Same in the SQL editor; on Pro we enable them for your project on request (see <a href="/docs/database#extensions" class="text-eurobase-600 hover:underline">Postgres extensions</a>).</li>
					<li>Views without <code class="bg-gray-100 rounded px-1">WITH (security_invoker = true)</code>, and materialized views: both would skip your RLS policies. This includes dropping and recreating a view: add <code class="bg-gray-100 rounded px-1">security_invoker</code> when you do (see <a href="/docs/rls" class="text-eurobase-600 hover:underline">chapter 12</a>).</li>
				</ul>
				<p class="text-sm text-gray-700 leading-relaxed">
					Plain <code class="bg-gray-100 rounded px-1">LANGUAGE plpgsql</code> functions and triggers are fine. Bulk data loads belong in the SDK/REST data path, not migrations.
				</p>

				<h4 id="catalog-checks" class="text-sm font-semibold text-gray-800 mt-4 scroll-mt-20">Checking whether something exists (DO blocks, functions, edge functions, cron)</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					On Free and Pro all projects share one database, so the PostgreSQL system catalogs (<code class="bg-gray-100 rounded px-1">pg_class</code>, <code class="bg-gray-100 rounded px-1">pg_constraint</code>, <code class="bg-gray-100 rounded px-1">pg_proc</code>, <code class="bg-gray-100 rounded px-1">pg_tables</code>, <code class="bg-gray-100 rounded px-1">pg_policies</code>, <code class="bg-gray-100 rounded px-1">pg_settings</code>, <code class="bg-gray-100 rounded px-1">pg_timezone_names</code>, &hellip;) and the functions that print definitions or sizes (<code class="bg-gray-100 rounded px-1">pg_get_constraintdef</code>, <code class="bg-gray-100 rounded px-1">pg_get_functiondef</code>, <code class="bg-gray-100 rounded px-1">obj_description</code>, <code class="bg-gray-100 rounded px-1">pg_total_relation_size</code>, &hellip;) aren&rsquo;t available to project SQL &mdash; also not inside <code class="bg-gray-100 rounded px-1">DO</code> blocks, function bodies, edge functions (<code class="bg-gray-100 rounded px-1">ctx.db.sql</code>) or cron jobs. Use these instead; they see only your own project:
				</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li><strong>Does a table / function exist?</strong> <code class="bg-gray-100 rounded px-1">to_regclass('orders') IS NOT NULL</code>, <code class="bg-gray-100 rounded px-1">to_regprocedure('add_points(uuid, int)') IS NOT NULL</code>.</li>
					<li><strong>Tables, columns, constraints:</strong> <code class="bg-gray-100 rounded px-1">information_schema.tables</code>, <code class="bg-gray-100 rounded px-1">columns</code>, <code class="bg-gray-100 rounded px-1">table_constraints</code>, <code class="bg-gray-100 rounded px-1">key_column_usage</code>, <code class="bg-gray-100 rounded px-1">referential_constraints</code>. In the SQL editor and migrations, use them inside a <code class="bg-gray-100 rounded px-1">DO</code> block or function (a top-level statement can&rsquo;t name them, see above); in an edge function a plain <code class="bg-gray-100 rounded px-1">SELECT</code> works; a cron SQL job can call a function of yours that uses them. The definition columns of <code class="bg-gray-100 rounded px-1">views</code> and <code class="bg-gray-100 rounded px-1">triggers</code>, and <code class="bg-gray-100 rounded px-1">check_constraints</code>, aren&rsquo;t available.</li>
					<li><strong>Indexes:</strong> <code class="bg-gray-100 rounded px-1">CREATE INDEX IF NOT EXISTS</code>; columns: <code class="bg-gray-100 rounded px-1">ADD COLUMN IF NOT EXISTS</code>.</li>
					<li><strong>Is a time zone name valid?</strong> Try it. In a block or function: <code class="bg-gray-100 rounded px-1">PERFORM now() AT TIME ZONE tz;</code> and catch <code class="bg-gray-100 rounded px-1">invalid_parameter_value</code>. In an edge function: <code class="bg-gray-100 rounded px-1">SELECT now() AT TIME ZONE $1</code> and catch SQLSTATE <code class="bg-gray-100 rounded px-1">22023</code>.</li>
					<li><strong>Definitions:</strong> the schema API (<a href="/docs/rls" class="text-eurobase-600 hover:underline">chapter 12</a>), <code class="bg-gray-100 rounded px-1">getDbFunction</code> in MCP, and the Database page.</li>
				</ul>
				<div class="relative rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto mt-2">
					<pre>-- Add a constraint only if it isn't there yet
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM information_schema.table_constraints
     WHERE table_schema = current_schema()
       AND table_name = 'orders'
       AND constraint_name = 'orders_total_positive'
  ) THEN
    ALTER TABLE orders ADD CONSTRAINT orders_total_positive CHECK (total &gt;= 0);
  END IF;
END $$;</pre>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed">
					Team and Legal Team projects have their own database, which you own: the catalogs are available there.
				</p>

				<h4 class="text-sm font-semibold text-gray-900 mt-4">Who can use the tables a migration creates</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					You don&rsquo;t grant anything. A table created by a migration (or in the SQL editor) can be read and written by your app right away: the roles behind the SDK, REST API, RPC, edge functions and cron get <code class="bg-gray-100 rounded px-1">SELECT</code>, <code class="bg-gray-100 rounded px-1">INSERT</code>, <code class="bg-gray-100 rounded px-1">UPDATE</code> and <code class="bg-gray-100 rounded px-1">DELETE</code> on new tables and can use new sequences and call new functions. Which rows a caller may read or change is decided by your RLS policies (a table without RLS is open to all of them), so enable RLS and add policies in the same migration. Migrations can&rsquo;t run <code class="bg-gray-100 rounded px-1">GRANT</code> or <code class="bg-gray-100 rounded px-1">REVOKE</code> at all.
				</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li>Functions you call via RPC run as the caller (<code class="bg-gray-100 rounded px-1">SECURITY INVOKER</code>, the default), and so do trigger functions. Statements inside them have the same privileges and the same policies as the caller, including <code class="bg-gray-100 rounded px-1">UPDATE</code> and <code class="bg-gray-100 rounded px-1">INSERT</code> from a trigger.</li>
					<li><code class="bg-gray-100 rounded px-1">SELECT &hellip; FOR UPDATE</code> locks only rows the caller can both read and update: a row has to pass your <code class="bg-gray-100 rounded px-1">SELECT</code> and your <code class="bg-gray-100 rounded px-1">UPDATE</code> policies, otherwise it is skipped: not returned and not locked. Without an <code class="bg-gray-100 rounded px-1">UPDATE</code> policy, <code class="bg-gray-100 rounded px-1">FOR UPDATE</code> returns no rows.</li>
					<li>To check the result, call your tables and RPCs as real callers on a test project: a signed-in test user, the public key alone, and the secret key (see <a href="/docs/cli" class="text-eurobase-600 hover:underline">CLI &rarr; Testing RLS policies</a>). <code class="bg-gray-100 rounded px-1">GET .../schema/rls-audit</code> returns each table&rsquo;s RLS status (including <code class="bg-gray-100 rounded px-1">force_rls</code>) and flags tables without RLS (critical) or without policies (warning).</li>
				</ul>

				<h4 class="text-sm font-semibold text-gray-900 mt-4">Making tables read-only during a data migration</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					To stop every write to a table while you export or move its data (your app&rsquo;s users, secret-key clients, edge functions, cron jobs, and also your own SQL), add a trigger that refuses writes. Triggers fire for everyone, and only you can remove them. Reads keep working.
				</p>
				<pre class="bg-gray-900 text-gray-100 rounded-lg p-4 text-xs overflow-x-auto"><code>CREATE FUNCTION migration_freeze() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'table % is read-only during migration', TG_TABLE_NAME
    USING ERRCODE = '25006';
END $$;

-- once per table:
CREATE TRIGGER migration_freeze
  BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON legacy_table
  FOR EACH STATEMENT EXECUTE FUNCTION migration_freeze();

-- to lift it:
DROP TRIGGER migration_freeze ON legacy_table;
DROP FUNCTION migration_freeze();</code></pre>
				<p class="text-sm text-gray-700 leading-relaxed">
					While it&rsquo;s on, REST and RPC writes get <code class="bg-gray-100 rounded px-1">409</code> with <code class="bg-gray-100 rounded px-1">{'{'}"error": "table legacy_table is read-only during migration", "code": "25006"{'}'}</code>; edge functions and cron jobs get the database error. Pause cron jobs that write to the table first. For a consistent copy of all tables, use the full project export (<a href="/docs/compliance" class="text-eurobase-600 hover:underline">Compliance</a>): it reads every table from one snapshot.
				</p>
				<p class="text-sm text-gray-700 leading-relaxed">
					The same goes for any error your own triggers or functions raise with <code class="bg-gray-100 rounded px-1">RAISE EXCEPTION</code>: REST returns <code class="bg-gray-100 rounded px-1">400</code> with your message and its code (e.g. <code class="bg-gray-100 rounded px-1">P0001</code>), as RPC does.
				</p>
			</div>
		</section>
