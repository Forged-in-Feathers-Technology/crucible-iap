// SPDX-License-Identifier: AGPL-3.0-or-later

const ORIGIN = 'http://crucible.invalid';

function hasControlChar(s: string): boolean {
	for (let i = 0; i < s.length; i++) {
		const c = s.charCodeAt(i);
		if (c <= 0x1f || c === 0x7f) return true;
	}
	return false;
}

function isAuthPage(pathname: string): boolean {
	return ['/login', '/callback'].some((p) => pathname === p || pathname.startsWith(p + '/'));
}

// safeNext returns a same-origin path to navigate to after sign-in, or fallback.
// Anything else (other origins, schemes, backslashes, login/callback loops) is refused so the
// login page cannot be used as an open redirect.
export function safeNext(raw: string | null | undefined, fallback = '/stacks'): string {
	if (typeof raw !== 'string') return fallback;
	if (!raw.startsWith('/') || raw.startsWith('//')) return fallback;
	if (raw.includes('\\') || hasControlChar(raw)) return fallback;
	let url: URL;
	try {
		url = new URL(raw, ORIGIN);
	} catch {
		return fallback;
	}
	if (url.origin !== ORIGIN) return fallback;
	let decoded = url.pathname;
	try {
		decoded = decodeURIComponent(url.pathname);
	} catch {
		return fallback;
	}
	if (isAuthPage(url.pathname) || isAuthPage(decoded)) return fallback;
	return url.pathname + url.search + url.hash;
}

// signInPath is the login page address that returns to path after sign-in.
export function signInPath(path: string | null | undefined): string {
	const next = safeNext(path, '/');
	return next === '/' ? '/login' : `/login?next=${encodeURIComponent(next)}`;
}

// isHardNavigation: /grafana is served by the proxy, not SvelteKit, so it needs a full page load.
export function isHardNavigation(path: string): boolean {
	return /^\/grafana(?:$|[/?#])/.test(path);
}
