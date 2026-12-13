// SPDX-License-Identifier: AGPL-3.0-or-later
import { spawn } from 'node:child_process';
import { readdir, readFile } from 'node:fs/promises';
import { get } from 'node:http';
import { createServer } from 'node:net';
import { join, relative, sep } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';

const ui = fileURLToPath(new URL('../', import.meta.url));
const routes = join(ui, 'src/routes');
const cspHeader = 'content-security-policy';

const expectedDirectives = {
	'default-src': "'self'",
	'style-src': "'self' 'unsafe-inline'",
	'img-src': "'self' data:",
	'connect-src': "'self'",
	'font-src': "'self'",
	'frame-ancestors': "'none'",
	'base-uri': "'self'",
	'form-action': "'self'",
	'object-src': "'none'"
};

async function discoverPages(directory) {
	const pages = [];
	for (const entry of await readdir(directory, { withFileTypes: true })) {
		const path = join(directory, entry.name);
		if (entry.isDirectory()) {
			pages.push(...await discoverPages(path));
		} else if (entry.name === '+page.svelte') {
			const segments = relative(routes, directory).split(sep);
			pages.push('/' + segments.filter(segment => !segment.startsWith('('))
				.map(segment => segment.replace(/\[+[^\]]+\]+/g, 'x')).join('/'));
		} else if (/^\+(page|layout|server)(\.server)?\.[jt]s$/.test(entry.name)) {
			const source = await readFile(path, 'utf8');
			if (/\bexport\s+(?:(?:const|let|var)\s+prerender\b|\{[^}]*\bprerender\b)/.test(source)) {
				throw new Error(`${relative(ui, path)} exports prerender`);
			}
		}
	}
	return pages;
}

async function freePort() {
	const listener = createServer();
	await new Promise((resolve, reject) => {
		listener.once('error', reject);
		listener.listen(0, '127.0.0.1', resolve);
	});
	const { port } = listener.address();
	await new Promise((resolve, reject) => listener.close(error => error ? reject(error) : resolve()));
	return port;
}

function request(origin, path) {
	return new Promise((resolve, reject) => {
		const req = get(new URL(path, origin), { signal: AbortSignal.timeout(5000) }, response => {
			response.setEncoding('utf8');
			let html = '';
			response.on('data', chunk => { html += chunk; });
			response.on('end', () => resolve({ response, html }));
			response.on('error', reject);
		});
		req.on('error', reject);
	});
}

function checkPage({ response, html }, fail) {
	if (response.statusCode >= 500) fail(`HTTP ${response.statusCode}`);
	const policies = response.headersDistinct[cspHeader] ?? [];
	if (policies.length !== 1) {
		fail(`expected one CSP header, got ${policies.length}`);
		return;
	}

	const directives = new Map();
	for (const directive of policies[0].split(';')) {
		const [name, ...values] = directive.trim().split(/\s+/);
		if (!name) continue;
		if (directives.has(name)) fail(`duplicate CSP directive ${name}`);
		directives.set(name, values);
	}
	for (const [name, expected] of Object.entries(expectedDirectives)) {
		if (directives.get(name)?.toSorted().join(' ') !== expected.split(' ').sort().join(' ')) {
			fail(`unexpected ${name}`);
		}
	}
	for (const name of directives.keys()) {
		if (name !== 'script-src' && !Object.hasOwn(expectedDirectives, name)) {
			fail(`unexpected CSP directive ${name}`);
		}
	}
	const scripts = directives.get('script-src') ?? [];
	const nonceSource = scripts.find(source => /^'nonce-[A-Za-z0-9+/_=-]+'$/.test(source));
	if (scripts.length !== 2 || !scripts.includes("'self'") || !nonceSource) {
		fail("script-src must contain 'self' and exactly one nonce");
		return;
	}
	const nonce = nonceSource.slice(7, -1);

	// Inspect opening tags while skipping comments and script/style bodies.
	const tags = /<!--[\s\S]*?-->|<([a-z][\w:-]*)(\s(?:[^"'<>]|"[^"]*"|'[^']*')*)?\s*\/?>/gi;
	let scriptCount = 0;
	for (let match; (match = tags.exec(html));) {
		if (!match[1]) continue;
		const tag = match[1].toLowerCase();
		const attributes = new Map();
		for (const attribute of (match[2] ?? '').matchAll(/([^\s=/>]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g)) {
			const [, name, doubleQuoted, singleQuoted, unquoted] = attribute;
			const value = doubleQuoted ?? singleQuoted ?? unquoted;
			if (/^on/i.test(name) && value !== undefined) fail(`inline event handler ${name}`);
			if (/^(?:href|src|action|formaction|xlink:href)$/i.test(name) && /^\s*javascript:/i.test(value ?? '')) {
				fail(`javascript: URL in ${name}`);
			}
			const key = name.toLowerCase();
			if (!attributes.has(key)) attributes.set(key, value);
		}
		if (tag === 'script') {
			scriptCount++;
			if (attributes.get('nonce') !== nonce) fail('script is missing the response nonce');
		}
		if (tag === 'script' || tag === 'style') {
			const end = new RegExp(`</${tag}\\s*>`, 'gi');
			end.lastIndex = tags.lastIndex;
			if (end.exec(html)) tags.lastIndex = end.lastIndex;
		}
	}
	if (!scriptCount) fail('no script tags found');
	return nonce;
}

async function main() {
	const pages = [...new Set(await discoverPages(routes))].sort();
	for (const required of ['/login', '/callback', '/invite/x']) {
		if (!pages.includes(required)) throw new Error(`route discovery missed ${required}`);
	}
	const caddy = await readFile(new URL('../../deploy/caddy/Caddyfile', import.meta.url), 'utf8');
	if (caddy.split('\n').some(line => !line.trimStart().startsWith('#') && /content-security-policy/i.test(line))) {
		throw new Error('bundled Caddyfile changes the CSP header');
	}

	const port = await freePort();
	const origin = `http://127.0.0.1:${port}`;
	const server = spawn(process.execPath, ['build'], {
		cwd: ui,
		env: { ...process.env, HOST: '127.0.0.1', PORT: String(port), ORIGIN: origin },
		stdio: 'inherit'
	});
	let failed = false;
	const fail = (path, reason) => {
		failed = true;
		console.error(`FAIL ${path}: ${reason}`);
	};
	const stop = () => server.kill();
	process.once('exit', stop);
	process.once('SIGTERM', () => process.exit(143));
	process.once('SIGINT', () => process.exit(130));
	try {
		let firstLogin;
		for (let attempt = 0; attempt < 100; attempt++) {
			if (server.exitCode !== null) throw new Error(`UI server exited (${server.exitCode})`);
			try {
				firstLogin = await request(origin, '/login');
				break;
			} catch (error) {
				if (error.code !== 'ECONNREFUSED') throw error;
				await delay(100);
			}
		}
		if (!firstLogin) throw new Error('UI server did not start');

		let loginNonce;
		for (const path of pages) {
			try {
				const page = path === '/login' ? firstLogin : await request(origin, path);
				const nonce = checkPage(page, reason => fail(path, reason));
				if (path === '/login') loginNonce = nonce;
			} catch (error) {
				fail(path, error.message);
			}
		}
		const secondNonce = checkPage(await request(origin, '/login'), reason => fail('/login', reason));
		if (loginNonce && loginNonce === secondNonce) fail('/login', 'nonce reused on second request');
		if (failed) process.exitCode = 1;
		else console.log(`check-csp: OK (${pages.length} routes)`);
	} finally {
		stop();
		process.removeListener('exit', stop);
	}
}

main().catch(error => {
	console.error(`FAIL check-csp: ${error.message}`);
	process.exitCode = 1;
});
