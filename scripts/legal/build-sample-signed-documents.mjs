#!/usr/bin/env node
// Builds console/static/downloads/sample-signed-documents.pdf: an example of
// the signed documents Pro+ / Team / Legal Team customers can request in
// the console (Compliance → Legal documents), so they know what they'll
// get. Every page carries a large "SAMPLE" watermark; the customer is a
// made-up company and no real signature is included.
//
// Content comes from the published sources: docs/legal/v2/dpa.md (the
// DPA with its annexes, as rendered at /legal/dpa) and the Annex 3
// sub-processor table in that file. Re-run after changing the DPA:
//
//   node scripts/legal/build-sample-signed-documents.mjs
//
// Needs the console's node_modules (marked) and Google Chrome (headless
// print to PDF; set CHROME to override the path).

import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync, rmSync, mkdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../..');
const { marked } = await import(join(root, 'console/node_modules/marked/lib/marked.esm.js'));

const CHROME = process.env.CHROME ?? '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const OUT = join(root, 'console/static/downloads/sample-signed-documents.pdf');

// The made-up customer, as the request form would supply it.
const customer = {
	company: 'Example Company GmbH',
	address: 'Musterstraße 1, 10115 Berlin, Germany',
	signatory: 'Jane Example, Managing Director',
	project: 'example-shop',
};
const eurobase = {
	company: 'Eurobase OÜ',
	address: 'Ahtri 12, Tallinn 15551, Estonia',
	registry: '17557586',
	signatory: 'Authorised representative',
};

// Same clean-up as console/src/lib/legal.ts: drop the reviewer notes and
// the leading H1 (the title is printed separately).
function prepare(md) {
	if (md.startsWith('<!--')) md = md.slice(md.indexOf('-->') + 3).trimStart();
	if (md.startsWith('# ')) md = md.slice(md.indexOf('\n') + 1).trimStart();
	if (/\{\{[A-Z_]+\}\}/.test(md)) throw new Error('unsubstituted placeholder in the DPA source');
	return md;
}

const dpaMd = prepare(readFileSync(join(root, 'docs/legal/v2/dpa.md'), 'utf8'));
const version = (dpaMd.match(/\*\*Version ([^*]+)\*\*/) ?? [])[1] ?? '';
const dpaHtml = marked.parse(dpaMd, { async: false });

// Annex 3's table (the sub-processor snapshot) for the confirmation.
const annex3 = dpaMd.slice(dpaMd.indexOf('## Annex 3'));
const annex3Table = annex3.slice(annex3.indexOf('|'), annex3.indexOf('\n\n', annex3.indexOf('|')));
const annex3AsOf = (annex3.match(/As of ([^:]+):/) ?? [])[1] ?? '';
const subTableHtml = marked.parse(annex3Table, { async: false });

const esc = (s) => s.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);

function signatureBlock() {
	const party = (label, p) => `
		<div class="sig">
			<p class="sig-label">${label}</p>
			<p><strong>${esc(p.company)}</strong><br>${esc(p.address)}</p>
			<div class="sig-line"><span>Signature</span></div>
			<p>Name, role: ${esc(p.signatory)}</p>
			<p>Place, date: ____________________</p>
		</div>`;
	return `<div class="sigs">${party('For the Processor', eurobase)}${party('For the Controller', customer)}</div>`;
}

const html = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Sample signed documents — Eurobase</title>
<style>
	@page { size: A4; margin: 22mm 20mm 22mm 20mm; }
	body { font: 10.5pt/1.5 -apple-system, "Helvetica Neue", Arial, sans-serif; color: #1f2937; }
	.watermark { position: fixed; top: 50%; left: 50%; transform: translate(-50%, -50%) rotate(-35deg);
		font-size: 118pt; font-weight: 800; letter-spacing: 6pt; color: rgba(220, 38, 38, 0.13); z-index: 1000; pointer-events: none; }
	h1 { font-size: 20pt; margin: 0 0 4pt; }
	h2 { font-size: 13pt; margin: 18pt 0 6pt; break-after: avoid; }
	table { width: 100%; border-collapse: collapse; font-size: 8.5pt; margin: 8pt 0; }
	th, td { border: 1px solid #d1d5db; padding: 4pt 5pt; text-align: left; vertical-align: top; }
	th { background: #f3f4f6; }
	tr { break-inside: avoid; }
	code { font-size: 8.5pt; }
	.doc { break-before: page; }
	.doc:first-of-type { break-before: auto; }
	.meta { color: #4b5563; margin: 0 0 14pt; }
	.parties { border: 1px solid #d1d5db; padding: 8pt 10pt; margin: 10pt 0 14pt; }
	.parties p { margin: 3pt 0; }
	.sigs { display: flex; gap: 14mm; margin-top: 18pt; break-inside: avoid; }
	.sig { flex: 1; }
	.sig-label { font-weight: 600; text-transform: uppercase; font-size: 8.5pt; color: #4b5563; }
	.sig-line { height: 22mm; border-bottom: 1px solid #111827; position: relative; margin: 6pt 0 4pt; }
	.sig-line span { position: absolute; bottom: -12pt; left: 0; font-size: 7.5pt; color: #6b7280; }
	.sig p { margin: 14pt 0 0; }
	.cover p { margin: 6pt 0; }
	.note { background: #fef2f2; border: 1px solid #fecaca; padding: 8pt 10pt; color: #7f1d1d; }
</style></head><body>
<div class="watermark">SAMPLE</div>

<section class="doc cover">
	<h1>Signed documents: sample</h1>
	<p class="meta">What a customer on Pro+, Team or Legal Team receives after requesting signed documents in the Eurobase console (Compliance → Legal documents).</p>
	<p class="note">This is a sample. The company, address and signatory are made up, and nothing in it is signed. Your copies name your company as the controller and are sent as PDF to your account's email address. They are in English.</p>
	<h2>What's in a set</h2>
	<p><strong>1. Data Processing Agreement (DPA / AVV, Art. 28 GDPR)</strong>, version ${esc(version)}: the same text as the agreement you accepted at signup (/legal/dpa), with both parties named, including Annex 2 (technical and organisational measures) and Annex 3 (sub-processors), and a signature page.</p>
	<p><strong>2. Confirmation of the sub-processor list</strong>: a one-page letter from Eurobase listing the sub-processors authorised on the date of signing.</p>
	<p>You can request either or both. Anything else (for example a document your lawyer asks for) can be described in the request form.</p>
</section>

<section class="doc">
	<h1>Data Processing Agreement</h1>
	<div class="parties">
		<p><strong>Processor:</strong> ${esc(eurobase.company)}, ${esc(eurobase.address)}, registry code ${esc(eurobase.registry)}</p>
		<p><strong>Controller:</strong> ${esc(customer.company)}, ${esc(customer.address)}</p>
		<p><strong>Eurobase project:</strong> ${esc(customer.project)}</p>
	</div>
	${dpaHtml}
	<h2>Signatures</h2>
	<p>The parties sign this Data Processing Agreement, version ${esc(version)}, for the project named above.</p>
	${signatureBlock()}
</section>

<section class="doc">
	<h1>Confirmation of the sub-processor list</h1>
	<p class="meta">${esc(eurobase.company)} · ${esc(eurobase.address)} · registry code ${esc(eurobase.registry)}</p>
	<p>To: ${esc(customer.company)}, ${esc(customer.address)}</p>
	<p>Eurobase OÜ confirms that, as of ${esc(annex3AsOf)}, the sub-processors below are the ones authorised to process personal data on behalf of ${esc(customer.company)} for the Eurobase project <strong>${esc(customer.project)}</strong> under the Data Processing Agreement (Annex 3). Providers marked "when Customer enables it" process data only if the project uses that feature.</p>
	${subTableHtml}
	<p>Eurobase gives at least 30 days' notice before adding or replacing a sub-processor. The current list is always published at /legal/sub-processors.</p>
	<div class="sigs"><div class="sig">
		<p class="sig-label">For Eurobase OÜ</p>
		<div class="sig-line"><span>Signature</span></div>
		<p>Name, role: ${esc(eurobase.signatory)}</p>
		<p>Place, date: ____________________</p>
	</div><div class="sig"></div></div>
</section>
</body></html>`;

const work = mkdtempSync(join(tmpdir(), 'eb-sample-docs-'));
try {
	const htmlPath = join(work, 'sample.html');
	writeFileSync(htmlPath, html);
	mkdirSync(dirname(OUT), { recursive: true });
	execFileSync(CHROME, [
		'--headless', '--disable-gpu', '--no-pdf-header-footer',
		`--print-to-pdf=${OUT}`, `file://${htmlPath}`,
	], { stdio: 'inherit' });
	console.log(`wrote ${OUT}`);
} finally {
	rmSync(work, { recursive: true, force: true });
}
