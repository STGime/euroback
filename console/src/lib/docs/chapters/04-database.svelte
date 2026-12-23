<script lang="ts">
	let copiedId = $state('');
	async function copyCode(code: string, id: string) {
		try {
			await navigator.clipboard.writeText(code);
			copiedId = id;
			setTimeout(() => { if (copiedId === id) copiedId = ''; }, 1500);
		} catch {
			// clipboard unavailable — silently ignore
		}
	}
</script>

		<section id="database" class="scroll-mt-20">
			<h1 class="text-2xl font-bold text-gray-900 mb-1">4. Building the Database</h1>
			<p class="text-sm italic text-gray-500 mb-4">Alex needs a <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">clients</code> table for LexVault's law firm customers.</p>

			<div class="space-y-4">
				<p class="text-sm text-gray-700 leading-relaxed">
					The Database section is where you design your schema and manage data. Each project gets its own
					PostgreSQL schema with full SQL access: on Free and Pro in a shared PostgreSQL cluster, on Pro+, Team and Legal Team in a database of its own.
				</p>

				<h3 class="text-lg font-semibold text-gray-900">Creating a table</h3>

				<div class="flex items-start gap-3">
					<span class="flex h-7 w-7 items-center justify-center rounded-full bg-eurobase-100 text-xs font-bold text-eurobase-700 shrink-0">1</span>
					<div>
						<p class="text-sm font-medium text-gray-900">Click "New Table"</p>
						<p class="text-sm text-gray-600">In the Database view, hit the button in the top-right corner. Enter a table name &mdash; Alex types <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">clients</code>.</p>
					</div>
				</div>

				<div class="flex items-start gap-3">
					<span class="flex h-7 w-7 items-center justify-center rounded-full bg-eurobase-100 text-xs font-bold text-eurobase-700 shrink-0">2</span>
					<div>
						<p class="text-sm font-medium text-gray-900">Add columns</p>
						<p class="text-sm text-gray-600">Use the column editor to define your schema. Supported types include <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">text</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">integer</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">boolean</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">timestamp</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">uuid</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">jsonb</code>, and more.</p>
					</div>
				</div>

				<div class="flex items-start gap-3">
					<span class="flex h-7 w-7 items-center justify-center rounded-full bg-eurobase-100 text-xs font-bold text-eurobase-700 shrink-0">3</span>
					<div>
						<p class="text-sm font-medium text-gray-900">Set constraints</p>
						<p class="text-sm text-gray-600">Mark columns as primary key, not-null, unique, or add default values. Foreign keys link tables together.</p>
					</div>
				</div>

				<!-- SQL example -->
				<p class="text-sm text-gray-700 mt-2">Or use the <strong>SQL Runner</strong> (Database &rarr; SQL tab) to create tables with raw SQL:</p>

				<div class="relative rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto">
					<button
						onclick={() => copyCode("CREATE TABLE clients (\n  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),\n  name       text NOT NULL,\n  email      text UNIQUE NOT NULL,\n  firm_name  text,\n  plan       text DEFAULT 'free',\n  created_at timestamptz DEFAULT now()\n);", 'create-table')}
						class="absolute top-2 right-2 rounded bg-gray-700 px-2 py-1 text-[10px] text-gray-300 hover:bg-gray-600 cursor-pointer"
					>
						{copiedId === 'create-table' ? 'Copied!' : 'Copy'}
					</button>
					<pre>CREATE TABLE clients (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name       text NOT NULL,
  email      text UNIQUE NOT NULL,
  firm_name  text,
  plan       text DEFAULT 'free',
  created_at timestamptz DEFAULT now()
);</pre>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Working with data</h3>

				<p class="text-sm text-gray-700 leading-relaxed">
					Once your table exists, you can browse, create, edit, and delete rows directly in the console:
				</p>

				<ul class="text-sm text-gray-700 space-y-1.5 ml-4 list-disc">
					<li><strong>Add rows</strong> &mdash; click "Insert Row" to open the inline editor</li>
					<li><strong>Edit cells</strong> &mdash; click any cell to edit it in place</li>
					<li><strong>Filter &amp; sort</strong> &mdash; use the toolbar to filter by column values and sort ascending/descending</li>
					<li><strong>Pagination</strong> &mdash; navigate large tables with page controls</li>
					<li><strong>Bulk delete</strong> &mdash; select multiple rows with checkboxes and delete them at once</li>
				</ul>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Migration history</h3>

				<p class="text-sm text-gray-700 leading-relaxed">
					Database &rarr; <strong>Migration History</strong> shows a timeline of schema changes &mdash; tables created, columns added, indexes dropped, and so on. Each entry records the action, target table/column, and timestamp.
				</p>
				<p class="text-sm text-gray-700 leading-relaxed mt-2">
					The platform tracks DDL from any path that goes through the gateway: the console (Table Editor, SQL Runner), the SDK (<code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">eb.db.sql()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">eb.schema.createTable()</code>), and MCP tools (<code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">runSQL</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">createTable</code>).
				</p>
				<div class="mt-3 rounded-lg border border-amber-200 bg-amber-50 px-4 py-3">
					<p class="text-sm font-medium text-amber-900">Limitation: direct database access is not audited</p>
					<p class="mt-1 text-xs text-amber-800 leading-relaxed">
						Migration History tracks DDL that reaches the platform via the gateway. Schema changes made through a <strong>direct database connection</strong> &mdash; for example, <code class="rounded bg-amber-100 px-1 py-0.5 text-[11px] font-mono">psql</code> connected to your <code class="rounded bg-amber-100 px-1 py-0.5 text-[11px] font-mono">DATABASE_URL</code>, an ORM/migration tool running on your own infrastructure, or the Scaleway database console &mdash; <strong>do not appear</strong> in the history. They are real changes against your schema and your code/queries should still work, but the audit trail won't show them.
					</p>
					<p class="mt-2 text-xs text-amber-800 leading-relaxed">
						This is a deliberate trade-off: capturing every change uniformly would require Postgres superuser privileges, which managed-Postgres providers (Scaleway, RDS, etc.) reserve for themselves. If you need a complete audit trail, prefer the gateway-mediated paths (SQL Runner / SDK / MCP) over direct DB access for any schema-changing operation.
					</p>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Using the SDK</h3>

				<div class="relative rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto">
					<button
						onclick={() => copyCode("// Insert a client\nconst { data, error } = await eb.db\n  .from('clients')\n  .insert({ name: 'Acme Legal', email: 'info@acmelegal.eu', firm_name: 'Acme Legal GmbH' })\n\n// Read all clients\nconst { data: clients } = await eb.db\n  .from('clients')\n  .select('*')\n\n// Update a client by ID\nawait eb.db\n  .from('clients')\n  .update('some-uuid', { plan: 'pro' })\n\n// Delete a client by ID\nawait eb.db\n  .from('clients')\n  .delete('some-uuid')", 'sdk-crud')}
						class="absolute top-2 right-2 rounded bg-gray-700 px-2 py-1 text-[10px] text-gray-300 hover:bg-gray-600 cursor-pointer"
					>
						{copiedId === 'sdk-crud' ? 'Copied!' : 'Copy'}
					</button>
					<pre>// Insert a client
const {'{'} data, error {'}'} = await eb.db
  .from('clients')
  .insert({'{'} name: 'Acme Legal', email: 'info@acmelegal.eu', firm_name: 'Acme Legal GmbH' {'}'})

// Read all clients
const {'{'} data: clients {'}'} = await eb.db
  .from('clients')
  .select('*')

// Update a client by ID
await eb.db
  .from('clients')
  .update('some-uuid', {'{'} plan: 'pro' {'}'})

// Delete a client by ID
await eb.db
  .from('clients')
  .delete('some-uuid')</pre>
				</div>
				<p class="mt-3 text-sm text-gray-700 leading-relaxed">
					The request body of an insert, update, bulk delete, RPC call or SDK SQL query can be up to 1 MB (SQL from the console, MCP or CLI: 8 MB); larger requests get <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">413</code>. Store files in <a href="/docs/storage" class="text-eurobase-600 hover:text-eurobase-700">Storage</a> and keep a reference in the row.
				</p>

				<h3 id="how-sql-runs" class="text-lg font-semibold text-gray-900 mt-6">How your SQL runs</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Each way into your database runs your SQL in its own transaction, with its own search path (where unqualified names are looked up) and its own time limit:
				</p>
				<div class="mt-2 overflow-x-auto">
					<table class="w-full text-sm border border-gray-200 rounded-lg">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Path</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Transaction</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Search path</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Time limit</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100">
							<tr><td class="px-4 py-2 text-gray-700">Data API (REST) and RPC</td><td class="px-4 py-2">one per request</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code>, <code class="rounded bg-gray-100 px-1 text-xs font-mono">public</code></td><td class="px-4 py-2">30 seconds per request</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">SDK SQL (read-only)</td><td class="px-4 py-2">one per request</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code></td><td class="px-4 py-2">10 seconds per statement</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">SQL editor, MCP, CLI</td><td class="px-4 py-2">one per statement sent (the transaction endpoint runs several statements in one)</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code>, <code class="rounded bg-gray-100 px-1 text-xs font-mono">public</code></td><td class="px-4 py-2">10 seconds per statement</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Migrations</td><td class="px-4 py-2">one per migration file</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code></td><td class="px-4 py-2">30 seconds per request</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Edge functions (<code class="rounded bg-gray-100 px-1 text-xs font-mono">ctx.db.sql</code>)</td><td class="px-4 py-2">one per call</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code></td><td class="px-4 py-2">the function&rsquo;s own limit (<a href="/docs/edge-functions" class="text-eurobase-600 hover:text-eurobase-700">chapter 15</a>)</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Scheduled jobs</td><td class="px-4 py-2">one per run</td><td class="px-4 py-2">project schema, <code class="rounded bg-gray-100 px-1 text-xs font-mono">ext_pgcrypto</code></td><td class="px-4 py-2">30 seconds</td></tr>
						</tbody>
					</table>
				</div>
				<ul class="mt-3 list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li><strong>Transactions:</strong> everything one transaction in the table does commits or rolls back together, including the triggers it fires; deferred constraint triggers fire when it commits. An edge function that calls <code class="rounded bg-gray-100 px-1 text-xs font-mono">ctx.db.sql</code> twice runs two transactions. A transaction can&rsquo;t stay open across requests or calls, so to do several steps atomically, put them in one database function and call it once (through RPC, or with one <code class="rounded bg-gray-100 px-1 text-xs font-mono">ctx.db.sql</code> call).</li>
					<li><strong>Time limits:</strong> a lock wait counts towards them. A query stopped at its limit is cancelled in the database, and its locks are released.</li>
					<li><strong>Qualify <code class="rounded bg-gray-100 px-1 text-xs font-mono">public.</code> helpers:</strong> <code class="rounded bg-gray-100 px-1 text-xs font-mono">auth_uid()</code>, <code class="rounded bg-gray-100 px-1 text-xs font-mono">auth_email()</code> and <code class="rounded bg-gray-100 px-1 text-xs font-mono">auth_role()</code> live in your project schema and work everywhere. <code class="rounded bg-gray-100 px-1 text-xs font-mono">is_service_role()</code> and <code class="rounded bg-gray-100 px-1 text-xs font-mono">current_end_user_id()</code> live in <code class="rounded bg-gray-100 px-1 text-xs font-mono">public</code>, which some paths don&rsquo;t search: write <code class="rounded bg-gray-100 px-1 text-xs font-mono">public.is_service_role()</code>. Unqualified, they fail with <code class="rounded bg-gray-100 px-1 text-xs font-mono">42883</code> (function does not exist) in edge functions, SDK SQL, scheduled jobs and migrations.</li>
					<li><strong>Function bodies</strong> (SQL and PL/pgSQL) resolve names with the search path of whoever calls them, so the same function can behave differently on different paths. Qualify <code class="rounded bg-gray-100 px-1 text-xs font-mono">public.</code> references inside them; setting a search path, also in a function definition, isn&rsquo;t allowed. RLS policies resolve names when they&rsquo;re created and don&rsquo;t depend on the search path later.</li>
					<li><strong>System functions</strong> whose name starts with <code class="rounded bg-gray-100 px-1 text-xs font-mono">pg_</code> (such as <code class="rounded bg-gray-100 px-1 text-xs font-mono">pg_sleep()</code> or <code class="rounded bg-gray-100 px-1 text-xs font-mono">pg_current_xact_id()</code>) aren&rsquo;t supported on Free and Pro, also inside function bodies. To link rows written in one transaction, generate an id with <code class="rounded bg-gray-100 px-1 text-xs font-mono">gen_random_uuid()</code> and store it in each.</li>
				</ul>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Schema management</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					The <strong>Schema</strong> tab gives you a visual overview of all tables, their columns, types, and relationships. Use it to add indexes, manage foreign keys, and review your data model at a glance.
				</p>

				<h3 id="extensions" class="text-lg font-semibold text-gray-900 mt-6">Postgres extensions</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					On Free and Pro, projects share one database, and an extension belongs to the whole database. So extensions are managed by Eurobase: project SQL, migrations, scheduled jobs and edge functions can't create, update or remove them (<code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">CREATE</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">ALTER</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">DROP EXTENSION</code> are refused).
				</p>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<strong>Often no extension is needed:</strong> PostgreSQL has <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">gen_random_uuid()</code> for UUIDs and <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">sha256()</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">md5()</code> for hashing built in, available everywhere.
				</p>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<strong>pgcrypto, Free and Pro projects:</strong> its functions work on every path (SQL editor, migrations, data API and RPC, SDK SQL, edge functions, scheduled jobs), called by their plain name: <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">digest()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">hmac()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">gen_random_bytes()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">crypt()</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">gen_salt()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pgp_sym_encrypt()</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pgp_sym_decrypt()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pgp_pub_encrypt()</code> and the rest of pgcrypto. They live in the schema <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">ext_pgcrypto</code>, which comes right after your project&rsquo;s schema on every path; if you qualify a call, write <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">ext_pgcrypto.digest(&hellip;)</code> (not <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">public.</code>). Example: <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">SELECT encode(digest('text', 'sha256'), 'hex'), encode(gen_random_bytes(32), 'hex')</code>. Slow calls (a high bcrypt cost in <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">gen_salt('bf', n)</code>) count against the request&rsquo;s time limit like any query. On a Team project&rsquo;s own database you install extensions yourself.
				</p>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<strong>Pro:</strong> <a href="/support" class="text-eurobase-600 hover:text-eurobase-700">tell us</a> which extension you need, and we enable it for your project. Commonly requested:
				</p>
				<ul class="mt-2 list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li><code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">vector</code> (pgvector): embeddings and similarity search</li>
					<li><code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_trgm</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">fuzzystrmatch</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">unaccent</code>: fuzzy and accent-insensitive text search</li>
					<li><code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">citext</code> (case-insensitive text), <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">hstore</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">ltree</code> (tree paths)</li>
					<li><code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">btree_gin</code> / <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">btree_gist</code>: more index types</li>
				</ul>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					Extensions with network or file access, and server diagnostics, aren&rsquo;t offered on the shared database. Free projects can&rsquo;t add extensions.
				</p>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					<strong>Pro+, Team and Legal Team</strong> projects have their own database: install the extensions you need yourself over your direct connection (see <a href="/docs/connect-db" class="text-eurobase-600 hover:text-eurobase-700">chapter 25</a>). The SQL editor works too, except for extensions whose name starts with <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_</code> (such as <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_trgm</code>), which it refuses like any <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_</code> name.
				</p>
			</div>

			<div class="mt-6 text-right">
				<a href="/docs/storage" class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">
					Next: File Storage &rarr;
				</a>
			</div>
		</section>
