// SPDX-License-Identifier: AGPL-3.0-or-later
// @vitest-environment jsdom
import { describe, expect, it } from 'vitest';
import { renderMarkdown } from './markdown';
import { HOSTILE, NORMAL } from './markdown.fixtures';

function parse(html: string): HTMLElement {
	const host = document.createElement('div');
	host.innerHTML = html;
	return host;
}

const SAFE = /^(?:https?:|mailto:|#|\/|\.{1,2}\/)/i;

describe('renderMarkdown with a hostile README', () => {
	const host = parse(renderMarkdown(HOSTILE));

	it('drops every dangerous element', () => {
		for (const tag of [
			'script',
			'style',
			'iframe',
			'object',
			'embed',
			'form',
			'input',
			'svg',
			'math'
		]) {
			expect(host.querySelectorAll(tag).length, tag).toBe(0);
		}
	});

	it('drops every on* and style attribute', () => {
		for (const el of Array.from(host.querySelectorAll('*'))) {
			for (const name of el.getAttributeNames()) {
				expect(name.startsWith('on'), `${el.tagName} ${name}`).toBe(false);
			}
			expect(el.hasAttribute('style')).toBe(false);
		}
	});

	it('keeps only safe href and src values', () => {
		for (const el of Array.from(host.querySelectorAll('[href],[src]'))) {
			for (const attr of ['href', 'src']) {
				const v = el.getAttribute(attr);
				if (v === null) continue;
				expect(SAFE.test(v) || !v.includes(':'), `${attr}=${v}`).toBe(true);
			}
		}
	});

	it('keeps the text of unsafe links and removes only their href', () => {
		for (const text of ['plainjs', 'mixedjs', 'datahtml', 'vbs', 'leadspace', 'tabentity']) {
			const a = Array.from(host.querySelectorAll('a')).find((n) => n.textContent === text);
			expect(a, text).toBeTruthy();
			expect(a!.hasAttribute('href'), text).toBe(false);
		}
	});

	it('drops the data: image src', () => {
		const img = host.querySelector('img[alt="svgdata"]');
		expect(img?.hasAttribute('src') ?? false).toBe(false);
	});

	it('removes an author-supplied target=_self', () => {
		const a = Array.from(host.querySelectorAll('a')).find((n) => n.textContent === 'targeted');
		expect(a).toBeTruthy();
		expect(a!.getAttribute('target')).toBe('_blank');
		expect(a!.getAttribute('rel')).toBe('noopener noreferrer nofollow');
	});

	it('leaves no target=_self anywhere', () => {
		expect(host.querySelectorAll('[target="_self"]').length).toBe(0);
	});
});

describe('renderMarkdown with a normal README', () => {
	const host = parse(renderMarkdown(NORMAL));
	const link = (text: string) =>
		Array.from(host.querySelectorAll('a')).find((n) => n.textContent === text)!;

	it('renders the common elements', () => {
		for (const sel of [
			'h1',
			'strong',
			'em',
			'li',
			'pre > code',
			'table td',
			'details > summary',
			'kbd',
			'sup',
			'sub',
			'br'
		]) {
			expect(host.querySelector(sel), sel).toBeTruthy();
		}
	});

	it('opens external links in a new tab safely', () => {
		expect(link('ext').getAttribute('target')).toBe('_blank');
		expect(link('ext').getAttribute('rel')).toBe('noopener noreferrer nofollow');
	});

	it('gives mailto, relative and anchor links no target', () => {
		for (const text of ['mail', 'doc', 'anchor']) {
			expect(link(text).hasAttribute('target'), text).toBe(false);
			expect(link(text).hasAttribute('href'), text).toBe(true);
		}
	});

	it('keeps http(s) and relative image sources', () => {
		expect(host.querySelector('img[alt="remote"]')?.getAttribute('src')).toBe(
			'https://example.com/i.png'
		);
		expect(host.querySelector('img[alt="local"]')?.getAttribute('src')).toBe('./img/i.png');
	});
});

describe('renderMarkdown with empty input', () => {
	it('returns an empty string', () => {
		expect(renderMarkdown('')).toBe('');
		expect(renderMarkdown(null)).toBe('');
		expect(renderMarkdown(undefined)).toBe('');
	});
});
