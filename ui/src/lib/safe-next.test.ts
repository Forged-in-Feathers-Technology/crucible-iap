// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, expect, it } from 'vitest';
import { isHardNavigation, safeNext, signInPath } from './safe-next';

describe('safeNext', () => {
	const refused: Array<[string, string | null | undefined]> = [
		['null', null],
		['undefined', undefined],
		['empty', ''],
		['protocol-relative', '//evil.example'],
		['slash backslash', '/\\evil.example'],
		['absolute https', 'https://evil.example'],
		['javascript scheme', 'javascript:alert(1)'],
		['leading space', ' /stacks'],
		['newline in path', '/stacks\n/x'],
		['tab in path', '/sta\tcks'],
		['login with next', '/login?next=/x'],
		['login', '/login'],
		['login subpath', '/login/x'],
		['callback', '/callback'],
		['callback subpath', '/callback/x#a'],
		['dot segments into login', '/stacks/../login'],
		['encoded login', '/%6cogin'],
		['bad percent encoding', '/%E0%A4%A']
	];
	for (const [name, raw] of refused) {
		it(`falls back for ${name}`, () => {
			expect(safeNext(raw)).toBe('/stacks');
		});
	}

	it('uses the given fallback', () => {
		expect(safeNext('//evil.example', '/home')).toBe('/home');
	});

	it('keeps same-origin paths', () => {
		expect(safeNext('/stacks/1?tab=runs#x')).toBe('/stacks/1?tab=runs#x');
		expect(safeNext('/grafana/')).toBe('/grafana/');
		expect(safeNext('/grafana/d/crucible-main?orgId=1')).toBe('/grafana/d/crucible-main?orgId=1');
		expect(safeNext('/loginx')).toBe('/loginx');
	});
});

describe('isHardNavigation', () => {
	it('is true for /grafana paths', () => {
		for (const p of ['/grafana', '/grafana/', '/grafana/d/x', '/grafana?x=1', '/grafana#x']) {
			expect(isHardNavigation(p)).toBe(true);
		}
	});
	it('is false for other paths', () => {
		for (const p of ['/grafanax', '/stacks', '/monitoring']) {
			expect(isHardNavigation(p)).toBe(false);
		}
	});
});

describe('signInPath', () => {
	it('keeps the page that was asked for', () => {
		expect(signInPath('/runs/abc')).toBe('/login?next=%2Fruns%2Fabc');
	});

	it('is plain for the root page or an unsafe target', () => {
		expect(signInPath('/')).toBe('/login');
		expect(signInPath('//evil.example')).toBe('/login');
		expect(signInPath(null)).toBe('/login');
	});
});
