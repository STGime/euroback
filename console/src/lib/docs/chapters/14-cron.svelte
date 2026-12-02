		<section id="cron" class="scroll-mt-20">
			<h2 class="text-2xl font-bold text-gray-900 mb-1">14. Scheduled Jobs</h2>
			<p class="text-sm italic text-gray-500 mb-4">Alex needs to clean up expired sessions and send weekly reports automatically.</p>

			<div class="space-y-4">
				<p class="text-sm text-gray-700 leading-relaxed">
					Scheduled jobs let you run SQL statements or database functions on a recurring schedule. No server needed &mdash; Eurobase executes them automatically in your project's database.
				</p>

				<h3 class="text-lg font-semibold text-gray-900">Creating a scheduled job</h3>
				<ol class="text-sm text-gray-700 space-y-1.5 ml-4 list-decimal">
					<li>Go to the <strong>Cron</strong> tab in your project</li>
					<li>Click <strong>New Job</strong></li>
					<li>Give it a name (e.g. "Clean expired sessions")</li>
					<li>Choose a schedule preset or write a custom cron expression</li>
					<li>Select the action type: <strong>SQL</strong> (run a query) or <strong>RPC</strong> (call a function)</li>
					<li>Write the SQL or function name</li>
					<li>Click <strong>Create</strong></li>
				</ol>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Common examples</h3>

				<div class="space-y-3">
					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Clean up expired sessions (every hour)</p>
						<p class="text-xs text-gray-500 mt-0.5">Schedule: <code class="bg-white border border-gray-200 rounded px-1">0 * * * *</code></p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">DELETE FROM sessions WHERE expires_at &lt; now()</div>
					</div>

					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Send weekly digest (every Monday at 9am)</p>
						<p class="text-xs text-gray-500 mt-0.5">Schedule: <code class="bg-white border border-gray-200 rounded px-1">0 9 * * 1</code></p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">SELECT send_weekly_digest()</div>
					</div>

					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Archive old records (daily at midnight)</p>
						<p class="text-xs text-gray-500 mt-0.5">Schedule: <code class="bg-white border border-gray-200 rounded px-1">0 0 * * *</code></p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">INSERT INTO archive SELECT * FROM logs WHERE created_at &lt; now() - interval '30 days'; DELETE FROM logs WHERE created_at &lt; now() - interval '30 days';</div>
					</div>

					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Check pending orders (every 5 minutes)</p>
						<p class="text-xs text-gray-500 mt-0.5">Schedule: <code class="bg-white border border-gray-200 rounded px-1">*/5 * * * *</code></p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">SELECT process_pending_orders()</div>
					</div>
				</div>

				<h3 class="text-lg font-semibold text-gray-900 mt-6">Cron schedule reference</h3>
				<div class="rounded-lg border border-gray-200 overflow-hidden">
					<table class="w-full text-xs">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">Field</th>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">Values</th>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">Special</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100">
							<tr><td class="px-3 py-1.5 text-gray-700">Minute</td><td class="px-3 py-1.5 text-gray-500">0-59</td><td class="px-3 py-1.5 text-gray-500">* , */N</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700">Hour</td><td class="px-3 py-1.5 text-gray-500">0-23</td><td class="px-3 py-1.5 text-gray-500">* , */N</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700">Day of month</td><td class="px-3 py-1.5 text-gray-500">1-31</td><td class="px-3 py-1.5 text-gray-500">* , */N</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700">Month</td><td class="px-3 py-1.5 text-gray-500">1-12</td><td class="px-3 py-1.5 text-gray-500">* , */N</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700">Day of week</td><td class="px-3 py-1.5 text-gray-500">0-6 (Sun=0)</td><td class="px-3 py-1.5 text-gray-500">* , */N</td></tr>
						</tbody>
					</table>
				</div>
				<p class="text-sm text-gray-700 leading-relaxed mt-2">
					Each field is <code class="bg-gray-100 rounded px-1">*</code>, <code class="bg-gray-100 rounded px-1">*/N</code>, a number, or a comma list of these. Ranges (<code class="bg-gray-100 rounded px-1">1-5</code>) and names (<code class="bg-gray-100 rounded px-1">MON</code>) aren't supported &mdash; list the values instead: <code class="bg-gray-100 rounded px-1">0 9 * * 1,2,3,4,5</code> is weekdays at 9:00.
				</p>
				<p class="text-sm text-gray-700 leading-relaxed mt-2">
					<strong>Timezone:</strong> a job's schedule is read in its timezone, <strong>UTC</strong> unless you pick another one in the form (e.g. <code class="bg-gray-100 rounded px-1">Europe/Stockholm</code>, which follows daylight saving time). The form shows the next run times before you save, and the job list shows each job's next run. In zones with daylight saving time, a time in the hour that repeats in autumn runs twice, and a time in the hour skipped in spring doesn't run that day. Through the API, set <code class="bg-gray-100 rounded px-1">timezone</code> on the job.
				</p>
				<p class="text-sm text-gray-700 leading-relaxed mt-2">
					When both day of month and day of week are set, a job runs only on days that match <strong>both</strong> (standard cron runs on either): <code class="bg-gray-100 rounded px-1">0 9 13 * 5</code> runs on Friday the 13th only.
				</p>

				<div class="rounded-lg border border-gray-200 bg-gray-50 p-3 mt-3">
					<p class="text-xs font-semibold text-gray-700 mb-1">Quick reference</p>
					<div class="grid grid-cols-2 gap-x-6 gap-y-0.5 text-xs text-gray-600">
						<span><code class="bg-white border border-gray-200 rounded px-1">* * * * *</code> &mdash; every minute</span>
						<span><code class="bg-white border border-gray-200 rounded px-1">*/5 * * * *</code> &mdash; every 5 minutes</span>
						<span><code class="bg-white border border-gray-200 rounded px-1">0 * * * *</code> &mdash; every hour</span>
						<span><code class="bg-white border border-gray-200 rounded px-1">0 0 * * *</code> &mdash; daily at midnight</span>
						<span><code class="bg-white border border-gray-200 rounded px-1">0 9 * * 1</code> &mdash; Monday 9am</span>
						<span><code class="bg-white border border-gray-200 rounded px-1">0 0 1 * *</code> &mdash; 1st of month</span>
					</div>
				</div>

				<div class="rounded-lg border border-eurobase-200 bg-eurobase-50/50 px-4 py-3 flex gap-3 mt-3">
					<svg class="h-5 w-5 text-eurobase-600 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="m11.25 11.25.041-.02a.75.75 0 0 1 1.063.852l-.708 2.836a.75.75 0 0 0 1.063.853l.041-.021M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9-3.75h.008v.008H12V8.25Z" />
					</svg>
					<div class="text-sm text-eurobase-800">
						<p><strong>Plan limits:</strong> Free plan includes 2 scheduled jobs. Pro plan has unlimited jobs.</p>
						<p class="mt-1">Jobs run in your project's own schema, as your project's database role &mdash; they can't reach other schemas. One statement per job, run in its own transaction: everything it does, including what the functions it calls change, commits together or not at all. Each run may take up to 30 seconds.</p>
						<p class="mt-1"><strong>Not allowed in a SQL job:</strong> <code class="bg-white/50 rounded px-1">DO</code> blocks, <code class="bg-white/50 rounded px-1">CREATE FUNCTION</code> / <code class="bg-white/50 rounded px-1">CREATE PROCEDURE</code> and temporary objects (all allowed in the SQL editor), plus what the SQL editor refuses too: <code class="bg-white/50 rounded px-1">set_config()</code>, role and privilege statements, extension statements (<code class="bg-white/50 rounded px-1">CREATE</code> / <code class="bg-white/50 rounded px-1">ALTER</code> / <code class="bg-white/50 rounded px-1">DROP EXTENSION</code>), and references to other schemas or the system catalogs. The job is refused when you save it. For multi-step logic, create a function in the SQL editor and call it from the job, e.g. <code class="bg-white/50 rounded px-1">SELECT my_function();</code></p>
						<p class="mt-1"><strong>Test Run</strong> runs the statement exactly like a scheduled run (same role, same <em>Run as service role</em> setting, same checks), then <strong>always rolls back</strong> &mdash; including changes made by the functions it calls. Nothing is committed (sequence values still advance). A Test Run may take up to 25 seconds. The console shows the Test Run button for SQL jobs; to test a function, use a SQL job with <code class="bg-white/50 rounded px-1">SELECT my_function();</code></p>
						<p class="mt-1"><strong>Run as service role</strong> (default for new jobs): row-level security policies see the job as the service role, like an edge function called without a user, so policies that allow the service role apply and housekeeping jobs (purging expired rows, rollups) can reach rows across users. Custom policies that don't check for the service role still apply as written. With it off, the job has no user context and only sees rows your policies allow to everyone. Jobs created before this option existed have it off; switch it on in the job's settings.</p>
					</div>
				</div>

				<h4 class="text-sm font-semibold text-gray-700 mt-4">Running a job once</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					Jobs always repeat on their schedule; there is no "run once" option. For a one-time task (seeding data, a backfill):
				</p>
				<ol class="list-decimal pl-5 text-sm text-gray-700 leading-relaxed mt-1 space-y-0.5">
					<li>Put the work in a function and make it safe to run twice &mdash; e.g. return early if the data already exists.</li>
					<li>Create a SQL job with <code class="bg-gray-100 rounded px-1">SELECT my_function();</code> and check it with <strong>Test Run</strong> (rolled back).</li>
					<li>Save the job with a schedule a few minutes ahead &mdash; the form shows when it will next run.</li>
					<li>Check the job's run history, then delete or disable the job.</li>
				</ol>
			<h3 class="text-lg font-semibold text-gray-900 mt-6">RPC Functions</h3>
				<p class="text-sm text-gray-700 leading-relaxed">
					RPC (Remote Procedure Call) functions are reusable PostgreSQL functions stored in your database. Unlike raw SQL cron actions, functions can contain complex logic (loops, conditionals, error handling) and can be called from both cron jobs and your app via the SDK.
				</p>

				<div class="rounded-lg border border-amber-200 bg-amber-50/60 px-4 py-3 mt-2">
					<p class="text-sm text-amber-900"><span class="font-semibold">RPC vs Cron Job vs DB Trigger vs Edge Function:</span> Eurobase has four kinds of "server-side code" and the distinction matters. Quick gist: RPC = callable SQL (this section). Cron Job = scheduled SQL (above). DB Trigger = reactive SQL fired by row events on a table (managed in Database &rarr; Triggers). <a href="/docs/edge-functions" class="text-amber-900 underline cursor-pointer">Edge Function</a> = TypeScript in a Deno container, for external API calls and JS-ecosystem things. The <a href="/docs/edge-functions" class="text-amber-900 underline cursor-pointer">full comparison table</a> in the Edge Functions chapter has language, transactional semantics, and use cases side by side.</p>
				</div>

				<h4 class="text-sm font-semibold text-gray-700 mt-4">Creating a function</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					When creating a cron job, select "RPC Function" and click "Create New Function". Choose a name, language, return type, and write the function body.
				</p>

				<div class="mt-3 space-y-3">
					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Example: Delete old notifications (void — for cron)</p>
						<p class="text-xs text-gray-500 mt-0.5">Language: PL/pgSQL &middot; Returns: void</p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">BEGIN<br/>&nbsp;&nbsp;DELETE FROM notifications WHERE created_at &lt; now() - interval '30 days';<br/>END;</div>
						<p class="text-xs text-gray-500 mt-1.5">Expired sessions and email tokens are cleaned up by the platform; your functions can't read or change those tables.</p>
					</div>

					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Example: Get active user count (integer — for SDK)</p>
						<p class="text-xs text-gray-500 mt-0.5">Language: SQL &middot; Returns: integer</p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">SELECT count(*)::integer FROM users WHERE last_sign_in_at > now() - interval '30 days';</div>
					</div>

					<div class="rounded-lg border border-gray-200 bg-gray-50 p-3">
						<p class="text-xs font-semibold text-gray-700">Example: Generate daily stats (jsonb — for SDK)</p>
						<p class="text-xs text-gray-500 mt-0.5">Language: PL/pgSQL &middot; Returns: jsonb</p>
						<div class="mt-1.5 rounded bg-gray-900 px-2.5 py-1.5 font-mono text-[11px] text-green-400">DECLARE result jsonb;<br/>BEGIN<br/>&nbsp;&nbsp;SELECT jsonb_build_object(<br/>&nbsp;&nbsp;&nbsp;&nbsp;'total_users', (SELECT count(*) FROM users),<br/>&nbsp;&nbsp;&nbsp;&nbsp;'active_today', (SELECT count(*) FROM users WHERE last_sign_in_at > now() - interval '1 day')<br/>&nbsp;&nbsp;) INTO result;<br/>&nbsp;&nbsp;RETURN result;<br/>END;</div>
					</div>
				</div>

				<h4 class="text-sm font-semibold text-gray-700 mt-4">Return types explained</h4>
				<div class="rounded-lg border border-gray-200 overflow-hidden mt-2">
					<table class="w-full text-xs">
						<thead class="bg-gray-50">
							<tr>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">Type</th>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">When to use</th>
								<th class="px-3 py-2 text-left text-gray-600 font-semibold">SDK result</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100">
							<tr><td class="px-3 py-1.5 text-gray-700 font-mono">void</td><td class="px-3 py-1.5 text-gray-500">Cron jobs, cleanup tasks, side effects only</td><td class="px-3 py-1.5 text-gray-500">null</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700 font-mono">text</td><td class="px-3 py-1.5 text-gray-500">Return a message or formatted string</td><td class="px-3 py-1.5 text-gray-500">"hello world"</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700 font-mono">integer</td><td class="px-3 py-1.5 text-gray-500">Return a count or numeric value</td><td class="px-3 py-1.5 text-gray-500">42</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700 font-mono">boolean</td><td class="px-3 py-1.5 text-gray-500">Return true/false checks</td><td class="px-3 py-1.5 text-gray-500">true</td></tr>
							<tr><td class="px-3 py-1.5 text-gray-700 font-mono">jsonb</td><td class="px-3 py-1.5 text-gray-500">Return structured data (objects, arrays)</td><td class="px-3 py-1.5 text-gray-500">{"{'key': 'value'}"}</td></tr>
						</tbody>
					</table>
				</div>

				<h4 class="text-sm font-semibold text-gray-700 mt-4">Viewing, editing and exporting a function</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					Click a function under <strong>Cron &amp; RPC &rarr; Functions</strong> to see its full <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">CREATE OR REPLACE FUNCTION</code> statement. <strong>Open in SQL editor</strong> puts it in a new editor tab: change it there and run it to update the function in place &mdash; nothing needs to be dropped. Functions you created with SQL show up here too, with their arguments. One exception: a function marked <em>security definer</em> can't be recreated as one from your SQL (<code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">SECURITY DEFINER</code> isn't accepted), so ask support before changing it.
				</p>
				<ul class="mt-1 text-sm text-gray-700 space-y-1.5 ml-4 list-disc">
					<li><strong>CLI:</strong> <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">eurobase functions get &lt;name&gt; &gt; &lt;name&gt;.sql</code> saves the definition; <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">--args "team_id uuid"</code> picks one of several functions with the same name.</li>
					<li><strong>API:</strong> <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">GET /platform/projects/$PROJECT_ID/schema/functions/&lt;name&gt;?args=&hellip;</code> (Developer role) returns the function with its <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">definition</code>; without <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">args</code>, a name with several overloads answers 409 with the candidates.</li>
					<li><strong>MCP:</strong> <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">listDbFunctions</code> and <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">getDbFunction</code>.</li>
					<li><strong>Trigger functions and platform helpers:</strong> these lookups also return your trigger functions (their names: <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">GET .../schema/functions/triggers</code>, or a table&rsquo;s triggers under Database) and the helpers the platform installs in every project, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">auth_uid()</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">auth_role()</code> and <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">auth_email()</code>, marked <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">"platform": true</code>. The helpers are managed by the platform and are the same in every project; don&rsquo;t change them from SQL, because your RLS policies depend on them.</li>
					<li><strong>All at once:</strong> a full project export (Compliance &rarr; Export) includes <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">schema/schema.sql</code> with every function.</li>
				</ul>
				<p class="mt-2 text-sm text-gray-700 leading-relaxed">
					Reading <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_proc</code>, <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">pg_get_functiondef()</code> or <code class="rounded bg-gray-100 px-1.5 py-0.5 text-xs font-mono text-gray-700">information_schema</code> from your own SQL is refused (the system catalogs aren't scoped to your project), so these are the ways to get a definition.
				</p>

				<h4 class="text-sm font-semibold text-gray-700 mt-4">Calling functions from the SDK</h4>
				<p class="text-sm text-gray-700 leading-relaxed">
					Functions with a return type (not void) can be called from your app. The return value is sent back as JSON.
				</p>
				<div class="relative rounded-lg bg-gray-900 p-4 text-xs font-mono text-green-400 overflow-x-auto mt-2">
					<pre>// Call an RPC function from the SDK
const {'{'} data, error {'}'} = await eb.db.rpc('get_active_user_count')
console.log(data) // 42

// Call a function that returns JSON
const {'{'} data: stats {'}'} = await eb.db.rpc('generate_daily_stats')
console.log(stats) // {'{'} total_users: 150, active_today: 23 {'}'}</pre>
				</div>

				<div class="rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 mt-3">
					<p class="text-sm text-amber-900"><span class="font-semibold">Anyone with your public key can call any function.</span> <code class="bg-white/50 rounded px-1">POST /v1/db/rpc/&lt;name&gt;</code> doesn't check which key was used, and who may execute a function can't be restricted with <code class="bg-white/50 rounded px-1">GRANT</code> / <code class="bg-white/50 rounded px-1">REVOKE</code>. Policies still apply to the tables a function reads and writes, but a function meant only for your server (credits, payouts, admin fixes) must check the caller itself:</p>
					<div class="relative rounded-lg bg-gray-900 p-3 text-xs font-mono text-green-400 overflow-x-auto mt-2">
						<pre>IF NOT public.is_service_role() THEN
  RAISE EXCEPTION 'server only';
END IF;</pre>
					</div>
					<p class="text-sm text-amber-900 mt-2">For a function signed-in users may call, check <code class="bg-white/50 rounded px-1">auth_uid()</code> instead; it only has a value when the call carries a user token.</p>
				</div>

				<div class="rounded-lg border border-eurobase-200 bg-eurobase-50/50 px-4 py-3 flex gap-3 mt-3">
					<svg class="h-5 w-5 text-eurobase-600 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="m11.25 11.25.041-.02a.75.75 0 0 1 1.063.852l-.708 2.836a.75.75 0 0 0 1.063.853l.041-.021M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9-3.75h.008v.008H12V8.25Z" />
					</svg>
					<div class="text-sm text-eurobase-800">
						<p><strong>Cron + SDK tip:</strong> Create a function that returns <code class="bg-white/50 rounded px-1">void</code> for cron (e.g. cleanup tasks), and separate functions that return data for your SDK calls (e.g. stats, reports). A function can do both &mdash; perform side effects and return a result.</p>
					</div>
				</div>
			</div>

			<div class="mt-6 text-right">
				<a href="/docs/edge-functions" class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">
					Next: Edge Functions &rarr;
				</a>
			</div>
		</section>
