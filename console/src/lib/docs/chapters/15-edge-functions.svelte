		<section id="edge-functions" class="scroll-mt-20">
			<h2 class="text-2xl font-bold text-gray-900 mb-1">15. Edge Functions</h2>
			<p class="text-sm italic text-gray-500 mb-4">Alex needs to process a payment webhook and update an order — this requires custom server-side logic beyond SQL.</p>

			<div class="space-y-4">
				<p class="text-sm text-gray-700 leading-relaxed">
					Edge Functions are serverless TypeScript/JavaScript functions that run on Eurobase's EU-sovereign infrastructure. They let you write custom server-side logic — payment processing, external API integrations, data transformations — without managing any servers.
				</p>

				<div class="rounded-lg bg-blue-50 border border-blue-200 px-4 py-3">
					<p class="text-sm text-blue-800"><span class="font-semibold">EU Sovereign:</span> Edge Functions run on Scaleway infrastructure in France. Unlike other platforms that route through US-hosted runtimes, your code and secrets never leave the EU.</p>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Server-side logic in Eurobase: four kinds, when to pick which</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Eurobase has four distinct surfaces for "code that runs on the server." The SDK shapes look similar in places, so it's worth getting the distinction clear before you start building. <strong>RPC functions</strong> and <strong>DB triggers</strong> are both PostgreSQL functions but with different invocation models; <strong>Cron jobs</strong> are scheduled wrappers around either an SQL statement or an RPC; <strong>Edge functions</strong> are a separate Deno runtime entirely.
				</p>
				<div class="overflow-x-auto">
					<table class="w-full text-sm border border-gray-200 rounded-lg">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-3 py-2 text-left font-medium text-gray-700 border-b align-top">&nbsp;</th>
								<th class="px-3 py-2 text-left font-medium text-gray-700 border-b align-top">Cron Job</th>
								<th class="px-3 py-2 text-left font-medium text-gray-700 border-b align-top">RPC Function</th>
								<th class="px-3 py-2 text-left font-medium text-gray-700 border-b align-top">DB Trigger</th>
								<th class="px-3 py-2 text-left font-medium text-gray-700 border-b align-top">Edge Function</th>
							</tr>
						</thead>
						<tbody class="text-xs">
							<tr>
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">What it is</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">A schedule that runs SQL or an RPC at a cron expression</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">A reusable Postgres function (SQL/PL-pgSQL) you call by name</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">A Postgres function bound to a row event on a table</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Serverless TS/JS in a Deno container</td>
							</tr>
							<tr class="bg-gray-50/40">
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">Where it runs</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Inside Postgres (cron worker fires the SQL/RPC)</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Inside Postgres</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Inside Postgres, in the row's transaction</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Deno container, outside the database</td>
							</tr>
							<tr>
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">How it's invoked</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">By the cron schedule (no caller)</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top"><code class="text-[11px]">eb.db.rpc('name')</code> from the SDK, or from a cron job</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Automatically, when an INSERT / UPDATE / DELETE / TRUNCATE happens on the attached table</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top"><code class="text-[11px]">eb.functions.invoke('name')</code> or HTTP</td>
							</tr>
							<tr class="bg-gray-50/40">
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">Language</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">SQL (or pick an RPC)</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">SQL or PL/pgSQL</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">PL/pgSQL (return type <code class="text-[11px]">trigger</code>)</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">TypeScript / JavaScript</td>
							</tr>
							<tr>
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">Transactional</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Yes — its own transaction at run time</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Yes — runs in the caller's transaction</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Yes — runs in the row operation's transaction (can roll it back by raising)</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">No — separate process</td>
							</tr>
							<tr class="bg-gray-50/40">
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">Where to manage it</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Cron &amp; RPC &rarr; Scheduled Jobs</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Cron &amp; RPC &rarr; Functions</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Function: Cron &amp; RPC &rarr; Functions (Returns: trigger). Attachment: Database &rarr; table &rarr; Triggers panel</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Functions tab</td>
							</tr>
							<tr>
								<td class="px-3 py-2 border-b font-medium text-gray-700 align-top">Use case examples</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Daily cleanup of expired sessions; weekly digest aggregation; archiving old rows</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Computed leaderboard, multi-statement bulk update, an atomic check-and-decrement, complex aggregate the SDK can call by name</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Enforcing a max-N-rows-per-user constraint on INSERT; auto-stamping <code class="text-[11px]">updated_at</code>; mirroring inserts into an audit table</td>
								<td class="px-3 py-2 border-b text-gray-700 align-top">Stripe / Mollie webhook; sending email via TEM; calling an external image-processing API; OAuth callback handling</td>
							</tr>
							<tr class="bg-gray-50/40">
								<td class="px-3 py-2 font-medium text-gray-700 align-top">Pick when</td>
								<td class="px-3 py-2 text-gray-700 align-top">You want something to run on a schedule, regardless of user activity</td>
								<td class="px-3 py-2 text-gray-700 align-top">Your app needs to call a chunk of DB-only logic by name, atomically</td>
								<td class="px-3 py-2 text-gray-700 align-top">A row change must always be accompanied by side-effect SQL — and the side effect must succeed or fail with the row change</td>
								<td class="px-3 py-2 text-gray-700 align-top">You need the JS ecosystem, an external HTTP call, or anything Postgres can't reach from within the database</td>
							</tr>
						</tbody>
					</table>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed">
					<strong>Mental model</strong>: Cron jobs are <em>scheduled SQL</em>; RPC is <em>callable SQL</em>; DB triggers are <em>reactive SQL</em>; edge functions are <em>everything else</em>. The first three all run inside Postgres and share its transactional model. Edge functions are a separate runtime that talks to the DB over the SDK like your app does.
				</p>
				<div class="rounded-lg border border-amber-200 bg-amber-50/60 px-4 py-3">
					<p class="text-sm text-amber-900"><strong>One subtle gotcha</strong>: a function that <code class="rounded bg-white border border-amber-200 px-1 text-xs">RETURNS trigger</code> is created in the same place as RPC functions, but it won't appear in the RPC list and can't be called via <code class="rounded bg-white border border-amber-200 px-1 text-xs">eb.db.rpc()</code>. It only exists to be attached to a table by a trigger. The Functions list filters it out so the surfaces stay honest. To attach it: Database tab &rarr; pick the table &rarr; expand the <strong>Triggers</strong> panel.</p>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed">
					<strong>Calling an RPC function</strong>: <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">eb.db.rpc('name', args)</code> in <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">@eurobase/sdk</code> 0.12.0 or later (returns <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">&#123; data, error, code &#125;</code>), or <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">POST /v1/db/rpc/&lt;name&gt;</code> with your API key (and the user's access token, so RLS applies) and the arguments as a JSON object by name, e.g. <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">&#123;"mission_id": "…"&#125;</code>. The answer is <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">&#123;"result": …&#125;</code>. When it fails, you get <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">&#123;"error": …, "code": …&#125;</code> with the Postgres error code: your own <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">RAISE EXCEPTION</code> message with 400 (code <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">P0001</code>), a permission or RLS denial with 403 (<code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">42501</code>), wrong arguments or bad values with 400, an unknown function with 404. Values from the database (an error's detail, e.g. a duplicate key) are left out, so the message is safe to show in your app. Your message comes through when you raise without a custom <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">ERRCODE</code> (or with one starting with <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono">P0</code>); other codes get a generic message for that kind of error (e.g. &ldquo;permission denied&rdquo; for 42501). To see the full error, run the function in the SQL editor.
				</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Creating a Function</h3>
				<p class="text-sm text-gray-700">From the console, navigate to <span class="font-mono text-sm bg-gray-100 px-1 rounded">Functions</span> tab and click <span class="font-mono text-sm bg-gray-100 px-1 rounded">+ New Function</span>. Give it a lowercase name with hyphens (e.g., <code>process-order</code>).</p>
				<p class="text-sm text-gray-700 mt-2">Or via CLI:</p>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto">eurobase edge-functions deploy process-order --file functions/process-order.ts</pre>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Function Structure</h3>
				<p class="text-sm text-gray-700">Write TypeScript or JavaScript and export your handler with <code>export default</code> (or <code>module.exports</code>). The runner passes <code>req</code> (a <code>Request</code>) and <code>ctx</code> (context). Code is compiled on deploy — types are stripped, not checked.</p>
				<p class="text-sm text-amber-700 bg-amber-50 border-l-4 border-amber-400 px-3 py-2 mt-2 rounded"><strong>Imports:</strong> a function is stored and run as one file. <code>eurobase edge-functions deploy</code> (CLI 0.6.6 or later) bundles what your file imports into it: relative files (<code>./util.ts</code>, <code>../_shared/cors.ts</code>), URLs (<code>https://esm.sh/…</code>), <code>npm:</code> and <code>jsr:</code> packages, and names from the <code>imports</code> of a <code>deno.json</code>. The function with its imports can be up to 1 MB, and libraries that need Node.js built-ins (<code>node:fs</code>, …) can't be used — take their browser or Deno build. A function can't read the machine's environment, so a library that looks its settings up there (an API key, a base URL) needs them passed in your code, from <code>ctx.env</code> or <code>ctx.vault</code>. The console editor and the MCP deploy tool take a single file without imports. A function written for Supabase (<code>Deno.serve</code>, <code>createClient</code>) is deployed as it is: see <em>Migrating from Supabase</em>.</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Reading the request (webhooks & APIs)</h3>
				<p class="text-sm text-gray-700">Your function receives the full incoming request, so it can act as a webhook receiver or small HTTP API:</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1 mt-2">
					<li><strong>Query string</strong> — <code>new URL(req.url).searchParams.get('token')</code></li>
					<li><strong>Custom headers</strong> — <code>req.headers.get('X-Signature')</code>, <code>X-Api-Key</code>, <code>X-Webhook-Id</code>, etc. are forwarded as sent.</li>
					<li><strong>Body</strong> — <code>await req.json()</code> / <code>req.text()</code>; <code>Content-Type</code> is preserved.</li>
				</ul>
				<p class="text-sm text-gray-700 mt-2">Withheld from your function so platform credentials don't leak: the auth that authenticates your call to Eurobase — the <code>Authorization</code>, <code>apikey</code>, <code>Cookie</code> headers <em>and</em> the <code>?apikey=</code> query param — plus Eurobase's internal <code>X-Eurobase-*</code> / <code>X-Project-*</code> / <code>X-Function-*</code> / <code>X-User-*</code> headers. For end-user identity on a <code>verify_jwt</code> function, use <code>ctx.user</code>. Put a partner's auth token in any other custom header (e.g. <code>X-Api-Key</code>, <code>X-Signature</code>) or query param (e.g. <code>?token=</code>).</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">TypeScript types (autocomplete + type-checking)</h3>
				<p class="text-sm text-gray-700">The full <code>req</code> and <code>ctx</code> shapes are shipped from the SDK as a types-only subpath. Import in your function source with a <code>type</code>-only import (bundlers elide it at build time):</p>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto whitespace-pre">import type &#123; EdgeHandler &#125; from '@eurobase/sdk/functions'

const handler: EdgeHandler = async (req, ctx) =&gt; &#123;
  const &#123; orderId &#125; = (await req.json()) as &#123; orderId: string &#125;
  const rows = await ctx.db.sql&lt;&#123; id: string; total: number &#125;&gt;(
    "SELECT id, total FROM orders WHERE id = $1",
    [orderId],
  )
  return Response.json(rows[0])
&#125;

export default handler</pre>
				<p class="text-sm text-gray-700 mt-2">Requires <code>@eurobase/sdk@0.7.0</code> or later. The exported types (<code>EdgeContext</code>, <code>EdgeHandler</code>, <code>EdgeUser</code>, <code>EdgeStorageUploadResult</code>, <code>EdgeSignedUrlResult</code>, <code>EdgeLogger</code>) mirror the runtime <code>ctx</code> the runner passes to your handler, so autocomplete and type-checking cover every helper. Note: <code>ctx.db.sql(...)</code> resolves to the bare row array — assign directly with <code>const rows = ...</code>, not destructured with <code>const &#123; rows &#125; = ...</code>.</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Example handler</h3>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto whitespace-pre">module.exports = async (req, ctx) =&gt; {"{"}{"\n"}  // Parse the incoming request{"\n"}  const {"{"} orderId {"}"} = await req.json();{"\n"}{"\n"}  // Query the database (scoped to your project){"\n"}  // ctx.db.sql resolves to the rows array directly.{"\n"}  const rows = await ctx.db.sql({"\n"}    "SELECT * FROM orders WHERE id = $1",{"\n"}    [orderId]{"\n"}  );{"\n"}  const order = rows[0];{"\n"}{"\n"}  // Read a secret from Vault{"\n"}  const apiKey = await ctx.vault.get("PAYMENT_API_KEY");{"\n"}{"\n"}  // Call an external API{"\n"}  const payment = await fetch("https://api.mollie.com/v2/payments", {"{"}{"\n"}    method: "POST",{"\n"}    headers: {"{"} Authorization: `Bearer ${"{"} apiKey {"}"}` {"}"},{"\n"}    body: JSON.stringify({"{"} amount: order.total {"}"}){"\n"}  {"}"});{"\n"}{"\n"}  // Return a response{"\n"}  return new Response(JSON.stringify({"{"} status: "ok" {"}"}), {"{"}{"\n"}    status: 200,{"\n"}    headers: {"{"} "Content-Type": "application/json" {"}"},{"\n"}  {"}"});{"\n"}{"}"};</pre>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Context API</h3>
				<div class="overflow-x-auto">
					<table class="w-full text-sm border border-gray-200 rounded-lg">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Property</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Description</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100">
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.db.sql(query, params)</td><td class="px-4 py-2 text-gray-600">Execute SQL scoped to your project schema. Each call is one statement in its own transaction; session state (temporary tables, session-level <code>SET</code>, advisory locks) does not carry over to the next call. A retryable "database is busy" error means your project's connection pool was full — retry after a short delay.</td></tr>
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.db.asService().sql(query, params)</td><td class="px-4 py-2 text-gray-600">The same, with the service role while a signed-in user is calling. Only for a function that has the setting switched on &mdash; see <em>Writes the user may not make</em> below.</td></tr>
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.vault.get(name)</td><td class="px-4 py-2 text-gray-600">Read an encrypted secret from Vault</td></tr>
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.env</td><td class="px-4 py-2 text-gray-600">Per-function environment variables</td></tr>
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.user.id / ctx.user.email</td><td class="px-4 py-2 text-gray-600">Authenticated user (if JWT required)</td></tr>
							<tr><td class="px-4 py-2 font-mono text-xs">ctx.log.info(msg) / .warn / .error</td><td class="px-4 py-2 text-gray-600">Structured logging (visible in Logs)</td></tr>
						</tbody>
					</table>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Invoking Functions</h3>
				<p class="text-sm text-gray-700">Functions are invoked via HTTP using your API key:</p>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto">POST https://your-project.eurobase.app/v1/functions/process-order{"\n"}Authorization: Bearer &lt;user-jwt&gt;{"\n"}apikey: eb_pk_...{"\n"}{"\n"}{"{"}"orderId": "abc-123"{"}"}</pre>

				<p class="text-sm text-gray-700 mt-2">Or via the SDK:</p>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto">const {"{"} data, error {"}"} = await eurobase.functions.invoke('process-order', {"{"}{"\n"}  body: {"{"} orderId: 'abc-123' {"}"},{"\n"}{"}"});</pre>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">CLI Commands</h3>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto"># List edge functions{"\n"}eurobase edge-functions list{"\n"}{"\n"}# Deploy from local file{"\n"}eurobase edge-functions deploy process-order -f functions/process-order.ts{"\n"}{"\n"}# View execution logs{"\n"}eurobase edge-functions logs process-order{"\n"}{"\n"}# Delete a function{"\n"}eurobase edge-functions delete process-order</pre>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Plan Limits</h3>
				<div class="overflow-x-auto">
					<table class="w-full text-sm border border-gray-200 rounded-lg">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Limit</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Free</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Pro</th>
								<th class="px-4 py-2 text-left font-medium text-gray-700 border-b">Team, Legal Team</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100">
							<tr><td class="px-4 py-2 text-gray-700">Functions per project</td><td class="px-4 py-2">50</td><td class="px-4 py-2">500</td><td class="px-4 py-2">no limit</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Execution timeout</td><td class="px-4 py-2">10 seconds</td><td class="px-4 py-2">60 seconds</td><td class="px-4 py-2">60 seconds</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Request body</td><td class="px-4 py-2">1 MB</td><td class="px-4 py-2">5 MB</td><td class="px-4 py-2">5 MB</td></tr>
							<tr><td class="px-4 py-2 text-gray-700">Memory per execution</td><td class="px-4 py-2">64 MB</td><td class="px-4 py-2">256 MB</td><td class="px-4 py-2">256 MB</td></tr>
						</tbody>
					</table>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed mt-2">The timeout applies however the function is called: over HTTP, from the console&rsquo;s Test, by a trigger or by a scheduled job. A function's code can be up to 1 MB.</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Calling your database functions (RPC)</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					From an edge function, call your database functions directly with <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.sql</code>, not through your project's API URL (<code class="bg-gray-100 border border-gray-200 rounded px-1">/v1/db/rpc/…</code>). Functions can't reach Eurobase API URLs: such a request gets no answer and runs into your timeout. <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.sql</code> needs no API key and no Vault secret.
				</p>
				<pre class="rounded-lg bg-gray-900 px-4 py-3 text-sm text-green-400 font-mono overflow-x-auto whitespace-pre mt-2">// a function that returns rows (RETURNS TABLE / SETOF)
const players = await ctx.db.sql(
  "SELECT * FROM team_roster($1)",
  [teamId]
);

// a function that returns one value
const [&#123; result &#125;] = await ctx.db.sql(
  "SELECT accept_invitation($1, $2) AS result",
  [invitationId, answer]
);</pre>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1 mt-2">
					<li><strong>Arguments</strong> go in the array as <code class="bg-gray-100 border border-gray-200 rounded px-1">$1</code>, <code class="bg-gray-100 border border-gray-200 rounded px-1">$2</code>, … Never build the SQL string from request input.</li>
					<li><strong>Who it runs as:</strong> when the function is called with a signed-in user's token, the SQL runs as that user: <code class="bg-gray-100 border border-gray-200 rounded px-1">auth_uid()</code> is that user and your RLS policies for signed-in users apply, exactly as for <code class="bg-gray-100 border border-gray-200 rounded px-1">eb.db.rpc()</code> from your app. With JWT verification on, calls without a signed-in user are refused. With it off, anyone with your public key can call the function, and calls without a user run as the service role, so check the caller before doing privileged work.</li>
					<li><strong>Writes the user may not make:</strong> a function called by a signed-in user often has to write something that user must not be able to write directly, such as a subscription or a credit balance. Call <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.asService().sql(…)</code> for those statements: your policies take their <code class="bg-gray-100 border border-gray-200 rounded px-1">is_service_role()</code> branch, and <code class="bg-gray-100 border border-gray-200 rounded px-1">auth_uid()</code> is still the caller, so you can record who asked. The next plain <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.sql</code> runs as the user again. It works only for a function that has the setting: deploy with <code class="bg-gray-100 border border-gray-200 rounded px-1">eurobase edge-functions deploy &lt;name&gt; --allow-service-role</code> (or <code class="bg-gray-100 border border-gray-200 rounded px-1">allow_service_role</code> in the API); without it the call throws when a user is calling (a call without a user is the service role anyway). Service SQL can do what a call without a signed-in user can: read and change every row of your tables, of your project's <code class="bg-gray-100 border border-gray-200 rounded px-1">users</code> table (password hashes included) and of the storage file records. So check the request in your code first and never put request input into the SQL text. Switching the setting or rolling a function back makes a new version; a rollback keeps the setting as it is.</li>
					<li><strong>Transactions and locks:</strong> each <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.sql</code> call is one statement in its own transaction. To change several rows together, put the steps in one database function and call that. This also applies to row locks: a <code class="bg-gray-100 border border-gray-200 rounded px-1">SELECT … FOR UPDATE</code> (or <code class="bg-gray-100 border border-gray-200 rounded px-1">FOR NO KEY UPDATE</code>) is released as soon as that call returns, so it doesn't protect the next call. Take the lock inside the database function that also does the write. Without a signed-in user (the service role), the function may lock rows of your tables and of <code class="bg-gray-100 border border-gray-200 rounded px-1">users</code>.</li>
					<li><strong>JSON arguments:</strong> pass a <code class="bg-gray-100 border border-gray-200 rounded px-1">json</code> / <code class="bg-gray-100 border border-gray-200 rounded px-1">jsonb</code> argument as the object itself, not as <code class="bg-gray-100 border border-gray-200 rounded px-1">JSON.stringify(…)</code>. For a <code class="bg-gray-100 border border-gray-200 rounded px-1">$1::jsonb</code> argument the value is converted to JSON for you, so a string that already holds JSON arrives as a JSON <em>string</em>: <code class="bg-gray-100 border border-gray-200 rounded px-1">jsonb_typeof($1)</code> is <code class="bg-gray-100 border border-gray-200 rounded px-1">'string'</code> and <code class="bg-gray-100 border border-gray-200 rounded px-1">$1-&gt;&gt;'key'</code> is <code class="bg-gray-100 border border-gray-200 rounded px-1">NULL</code>. If you already have the text, cast it through text instead: <code class="bg-gray-100 border border-gray-200 rounded px-1">$1::text::jsonb</code>.</li>
					<li><strong>Timestamps</strong> come back as JavaScript <code class="bg-gray-100 border border-gray-200 rounded px-1">Date</code> objects, which keep only milliseconds, while PostgreSQL stores microseconds. A <code class="bg-gray-100 border border-gray-200 rounded px-1">timestamptz</code> you read and pass back as a parameter (for example <code class="bg-gray-100 border border-gray-200 rounded px-1">updated_at = $1</code> as a check that a row hasn't changed) then no longer matches. Read it as text, <code class="bg-gray-100 border border-gray-200 rounded px-1">SELECT updated_at::text AS updated_at …</code>, and pass that string back as <code class="bg-gray-100 border border-gray-200 rounded px-1">$1::timestamptz</code>, or do the comparison inside SQL.</li>
					<li><strong>Errors</strong> are thrown: wrap the call in <code class="bg-gray-100 border border-gray-200 rounded px-1">try/catch</code>. The error's message is the database's, including your own <code class="bg-gray-100 border border-gray-200 rounded px-1">RAISE EXCEPTION</code> text, and <code class="bg-gray-100 border border-gray-200 rounded px-1">err.code</code> is its SQLSTATE: <code class="bg-gray-100 border border-gray-200 rounded px-1">"23505"</code> for a duplicate key, <code class="bg-gray-100 border border-gray-200 rounded px-1">"40P01"</code> for a deadlock, <code class="bg-gray-100 border border-gray-200 rounded px-1">"55P03"</code> when a lock wasn't available (<code class="bg-gray-100 border border-gray-200 rounded px-1">NOWAIT</code> or <code class="bg-gray-100 border border-gray-200 rounded px-1">lock_timeout</code>), <code class="bg-gray-100 border border-gray-200 rounded px-1">"57014"</code> when the query ran past the function's time limit (not worth retrying in the same call), and the code you set with <code class="bg-gray-100 border border-gray-200 rounded px-1">RAISE EXCEPTION … USING ERRCODE = '…'</code> (default <code class="bg-gray-100 border border-gray-200 rounded px-1">"P0001"</code>). Errors from Eurobase itself have no <code class="bg-gray-100 border border-gray-200 rounded px-1">code</code>; those worth retrying end in "retry shortly". Write <code class="bg-gray-100 border border-gray-200 rounded px-1">err.message</code> and <code class="bg-gray-100 border border-gray-200 rounded px-1">err.code</code> with <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.log.error()</code> so they appear in the function's log.</li>
				</ul>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Network access</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					Functions can call any public internet address (<code class="bg-gray-100 border border-gray-200 rounded px-1">fetch</code>, or raw TCP). Private and internal addresses aren't reachable, and neither are Eurobase API URLs: a <code class="bg-gray-100 border border-gray-200 rounded px-1">fetch</code> to <code class="bg-gray-100 border border-gray-200 rounded px-1">*.eurobase.app</code> fails at once with an error. Use <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.db.sql</code> for tables and database functions and <code class="bg-gray-100 border border-gray-200 rounded px-1">ctx.storage</code> for files; call auth endpoints (for example email verification) from your client app. To send email, use your email provider: its HTTPS API, or its SMTP server on a submission port (587, 465 or 2525) with your account's login. Port 25 (direct delivery to recipients' mail servers) is blocked.
				</p>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Use Cases</h3>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li><strong>Payment webhooks</strong> — Process Mollie callbacks, update order status</li>
					<li><strong>External integrations</strong> — Sync data to/from other EU SaaS</li>
					<li><strong>Custom auth logic</strong> — Post-signup hooks, role assignment</li>
					<li><strong>Data transformation</strong> — Parse CSVs, enrich records, generate reports</li>
					<li><strong>Notifications</strong> — Send emails, push notifications on events</li>
				</ul>
			</div>

			<div class="mt-6 text-right">
				<a href="/docs/logs" class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">
					Next: Monitoring with Logs &rarr;
				</a>
			</div>
		</section>
