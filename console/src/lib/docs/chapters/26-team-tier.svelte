		<section id="team-tier" class="scroll-mt-20">
			<h2 class="text-2xl font-bold text-gray-900 mb-1">26. Team tier &amp; backups <span class="text-sm font-normal text-emerald-700">(Pro+, Team &amp; Legal Team)</span></h2>
			<p class="text-sm italic text-gray-500 mb-4">
				Alex's first pilot law firm signs on. LexVault needs production isolation, daily backups, and a way to safely try schema changes without holding their breath.
			</p>

			<div class="rounded-md bg-sky-50 border border-sky-200 p-3 text-xs text-sky-900 mb-4">
				<strong>On Pro+?</strong> Your project has a database of its own too, so the backup, snapshot and restore steps in
				section 3, the direct connection (section 4) and the signed documents (section 5) work the same way for you.
				Organizations with SSO, support tickets and the beta window are Team only. Pro+ is self-serve: pick it when you
				create a new project (<strong>Projects → New project</strong>) and pay at checkout; the database is ready a few minutes later.
			</div>

			<div class="rounded-md bg-amber-50 border border-amber-200 p-3 text-xs text-amber-900 mb-4">
				<strong>Team: closed beta, by invitation.</strong> Team is not yet self-serve, and there is no free trial: every Team project runs its own dedicated database.
				Email <a href="mailto:contact@eurobase.app" class="underline hover:no-underline">contact@eurobase.app</a>
				with a short description of the workload; grants are manual, and we may ask a few questions first.
				Invited beta testers can run a Team project free of charge for 14 days from its creation. We email the owner 4 days before the end; after it the
				project is paused (nothing is deleted) until it moves to the paid plan.
			</div>

			<div class="rounded-xl border border-emerald-200 bg-emerald-50/50 p-5 mb-4 space-y-2">
				<h3 class="text-base font-semibold text-gray-900">How Team billing works <span class="text-xs font-normal text-emerald-800">(post-beta)</span></h3>
				<p class="text-sm text-gray-700">
					Every project has its own plan and is billed on its own, one subscription and one invoice line per project.
				</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li><strong>Team project — €149/mo</strong>: its own dedicated Postgres. The organisation features (SSO, invites, roles) come with it.</li>
					<li><strong>Pro project — €25/mo</strong> (shared cluster): as many as you need next to your Team projects. 5 GB DB, 50 GB storage, 100k MAU. The right choice for most internal tooling.</li>
					<li><strong>Free project — €0</strong>: up to 10 while the account has a paid project (2 otherwise), for staging, scratch and demos. Free-tier limits apply. If the paid projects end, the Free ones stay; new Free projects wait until there are fewer than 2.</li>
					<li><strong>Sample bills.</strong> 1 Team + 3 Pro = <strong>€224/mo</strong>. 2 Team + 1 Pro = <strong>€323/mo</strong>. 1 Team + 2 Free = <strong>€149/mo</strong>.</li>
				</ul>
				<p class="text-xs text-gray-600">
					A Team project stays on its dedicated database: it doesn't move to Pro or Free. When its subscription ends, the project is
					suspended, its database stays reachable on its connection URL for 30 days so you can copy your data, and then it is deleted.
					Subscribing again within those 30 days keeps it.
				</p>
			</div>

			<div class="rounded-xl border border-gray-200 bg-white p-6 space-y-4">
				<h3 class="text-base font-semibold text-gray-900">What Team unlocks (beyond Pro)</h3>
				<p class="text-xs text-gray-500">Marked <span class="rounded bg-sky-100 px-1 text-sky-800">Pro+</span>: also included with Pro+.</p>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1.5">
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>Dedicated Postgres instance</strong> in Paris, France — no shared cluster, no noisy neighbours. Each project is its own managed instance (Pro+ on a smaller one than Team).</li>
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>Automatic daily backups</strong> with 7-day retention, managed by the hosting provider.</li>
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>On-demand snapshots</strong> with an optional tag — take one before a risky migration, restore in a few clicks. Retention window shared with daily backups.</li>
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>Self-serve restore</strong> from any snapshot, no support ticket. 1 restore per calendar month is included.</li>
					<li><strong>Organizations + OIDC SSO</strong> so a company can share access under one identity provider — covered in the next chapter.</li>
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>Direct Postgres connection URL</strong> — the DSN reveal from chapter <a href="/docs/connect-db" class="text-eurobase-700 hover:underline cursor-pointer">25</a>.</li>
					<li><span class="rounded bg-sky-100 px-1 text-[11px] text-sky-800">Pro+</span> <strong>Signed compliance documents</strong> — a countersigned DPA / AVV with the technical and organisational measures, and a signed sub-processor confirmation, on request (section 5 below).</li>
				</ul>

				<div class="rounded-md bg-blue-50 border border-blue-200 p-3 text-xs text-blue-900">
					<strong>What's NOT in the beta yet.</strong> Say this up front to your own team so nobody plans around it:
					SAML SSO (OIDC only for now),
					domain-based SSO auto-provisioning (invitees must be added by email today),
					dev/staging/prod branches, preview function envs. PITR was removed in favour of snapshots.
				</div>

				<h3 class="text-base font-semibold text-gray-900 pt-2">1. Requesting beta access</h3>
				<ol class="list-decimal pl-5 text-sm text-gray-700 space-y-2">
					<li>
						Alex emails <a href="mailto:contact@eurobase.app" class="text-eurobase-700 hover:underline">contact@eurobase.app</a>
						from the same address they signed up with, with a short description of the workload
						(<em>"early-access pilot with a Berlin law firm, ~500 documents, GDPR-sensitive"</em>). We may reply with a few
						questions (team size, identity provider, data-residency requirements, timeline) before granting access.
					</li>
					<li>
						Ops flips <code class="rounded bg-gray-100 px-1 text-[11px]">team_beta_access</code> on Alex's account
						(there's a small superadmin panel for this — no direct DB writes needed on our side).
					</li>
					<li>
						On next page load, Alex sees three new affordances in the console:
						<ul class="list-disc pl-5 mt-1 space-y-0.5">
							<li>A <strong>Team</strong> plan option in the new-project modal.</li>
							<li>An <strong>Organizations</strong> entry in the sidebar.</li>
							<li>A <strong>Support</strong> entry in the sidebar — Team-tier tickets are prioritised.</li>
						</ul>
					</li>
				</ol>

				<h3 class="text-base font-semibold text-gray-900 pt-2">2. Creating a Team project</h3>
				<ol class="list-decimal pl-5 text-sm text-gray-700 space-y-2">
					<li>
						<strong>Projects → New project</strong>. Pick plan <strong>Team</strong>. Region defaults to
						<code class="rounded bg-gray-100 px-1 text-[11px]">fr-par</code> (Scaleway EU).
					</li>
					<li>
						Submit. Behind the scenes we enqueue a provisioning job that calls Scaleway to spin up a
						dedicated managed-PG instance, waits for it to hit <code class="rounded bg-gray-100 px-1 text-[11px]">state=active</code>,
						sets the backup schedule, and bootstraps the SDK runtime role.
					</li>
					<li>
						Wall-clock: <strong>90 seconds to 4 minutes</strong> typically; 15 minutes is the ceiling before the worker gives up.
					</li>
					<li>
						<strong>Pro+:</strong> the same, except that you pick <strong>Pro+</strong> and pay at checkout first; the database is created once the payment is confirmed.
					</li>
				</ol>

				<div class="rounded-md bg-amber-50 border border-amber-200 p-3 text-xs text-amber-900">
					<strong>No progress bar yet</strong> — the project sits in state <code class="rounded bg-amber-100 px-1">provisioning</code> until the worker flips it to <code class="rounded bg-amber-100 px-1">active</code>. Refresh the projects page to see the flip; if it's been over 15 minutes, open a support ticket.
				</div>

				<h3 class="text-base font-semibold text-gray-900 pt-2">3. Backups + snapshots</h3>
				<p class="text-sm text-gray-700">
					Alex's Team project is live. Before the first schema migration for the pilot, they want a rollback point. Everything in this section works the same on a Pro+ project.
				</p>
				<ol class="list-decimal pl-5 text-sm text-gray-700 space-y-2">
					<li>
						<strong>Project → Database → Backups</strong>. The list shows daily backups + any manual snapshots,
						with created-at, size, and an optional tag column.
					</li>
					<li>
						Click <strong>Create Snapshot</strong>. Optional tag (max 64 chars) — Alex types
						<code class="rounded bg-gray-100 px-1 text-[11px]">pre-migration-cases-v2</code> so future-Alex knows what this was for.
					</li>
					<li>
						Snapshot lands in a few seconds. Alex runs the migration; something breaks.
					</li>
					<li>
						On the snapshot row, click <strong>Restore</strong> → confirm modal → a progress panel takes over.
						Restore quota badge shows the current usage; 1 restore per calendar month is included, with the
						console blocking further self-serve restores after that (contact us for extras).
					</li>
				</ol>

				<div class="rounded-md bg-emerald-50 border border-emerald-200 p-3 text-xs text-emerald-900">
					<strong>Rollback semantics.</strong> Restore rewrites the tenant schema back to the snapshot state.
					Any data written after the snapshot is lost — the point of the snapshot is that Alex chose that moment.
					Storage objects in the project's S3 bucket are <strong>not</strong> included; those have their own
					lifecycle and can be handled via Legal Team's retention holds if you need them locked (chapter
					<a href="/docs/legal-tech" class="text-eurobase-700 hover:underline cursor-pointer">28</a>).
				</div>

				<div class="rounded-md bg-amber-50 border border-amber-200 p-3 text-xs text-amber-900 space-y-1">
					<p><strong>What changes after a restore.</strong> The snapshot is restored onto a new database server, and the project switches to it when the restore is done (a few minutes for a small database, longer for a large one). Your app, the SDK, functions and cron follow on their own. For tools that connect directly:</p>
					<ul class="list-disc pl-4 space-y-0.5">
						<li>The <strong>host and port</strong> in the connection URL change: copy the new URLs from <strong>Database → Connection</strong>.</li>
						<li>The owner password stays the same; the <strong>read-only password</strong> changes.</li>
						<li>Logins you created yourself come back without a password and can't sign in until you set one again (<code class="rounded bg-white/60 px-1 text-[11px]">ALTER ROLE … LOGIN PASSWORD …</code>).</li>
					</ul>
					<p>Data written after the snapshot, including while the restore runs, is not on the new server. Snapshots taken of the previous server leave the list with it; take a new snapshot once the restore is done. Tenant migrations applied after the snapshot run again on your next <code class="rounded bg-white/60 px-1 text-[11px]">migrations up</code>.</p>
					<p>The previous server stays available for a few days as a fallback (ask support), then it is deleted. If a restore fails or is interrupted, the project stays on the previous server and the attempt doesn't count toward the monthly restore.</p>
				</div>

				<h3 class="text-base font-semibold text-gray-900 pt-2">4. Connecting external tools</h3>
				<p class="text-sm text-gray-700">
					Team and Pro+ also unlock the direct <code class="rounded bg-gray-100 px-1 text-[11px]">DATABASE_URL</code> surface
					so Prisma / Drizzle / Payload / <code class="rounded bg-gray-100 px-1 text-[11px]">psql</code> / migration
					runners can connect straight to the dedicated instance. Chapter
					<a href="/docs/connect-db" class="text-eurobase-700 hover:underline cursor-pointer">25</a>
					walks that path in detail.
				</p>

				<h3 class="text-base font-semibold text-gray-900 pt-2">5. Signed compliance documents</h3>
				<p class="text-sm text-gray-700">
					The DPA you accepted when you signed up is already a valid contract under Art. 28 GDPR. When your auditor,
					board or customer needs a signed copy, open the Pro+ or Team project's <strong>Compliance</strong> page and click
					<strong>Request signed documents</strong> in the <strong>Legal documents</strong> card. Choose the documents
					(signed DPA / AVV with the technical and organisational measures, signed sub-processor confirmation, or
					something else; the documents are in English), and give your company's legal name, address and who signs
					on your side. We send the signed PDFs to your account's email address. The same card links the current DPA,
					sub-processor list, Terms, SLA and Privacy Policy on every plan. More in chapter
					<a href="/docs/compliance" class="text-eurobase-700 hover:underline cursor-pointer">17</a>.
				</p>

				<h3 class="text-base font-semibold text-gray-900 pt-2">6. Known rough edges (beta)</h3>
				<ul class="list-disc pl-5 text-sm text-gray-700 space-y-1">
					<li>No progress indicator during provisioning; refresh to check.</li>
					<li>Moving a project between a database of its own (Pro+, Team) and the shared cluster (Free, Pro) is not implemented, in either direction.</li>
				</ul>
			</div>

			<div class="mt-4">
				<a href="/docs/orgs-sso" class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">
					Next: Organizations &amp; SSO (OIDC) &rarr;
				</a>
			</div>
		</section>
