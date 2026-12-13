// SPDX-License-Identifier: AGPL-3.0-or-later
// @vitest-environment node
import { render } from 'svelte/server';
import { describe, expect, it } from 'vitest';
import Readme from './components/Readme.svelte';
import { renderMarkdown } from './markdown';
import { HOSTILE, NORMAL } from './markdown.fixtures';

describe('renderMarkdown without a DOM', () => {
	it('fails closed and returns an empty string', () => {
		expect(typeof window).toBe('undefined');
		expect(renderMarkdown(HOSTILE)).toBe('');
		expect(renderMarkdown(NORMAL)).toBe('');
	});
});

describe('Readme sink rendered on the server', () => {
	it('emits no hostile markup', () => {
		const { body } = render(Readme, { props: { source: HOSTILE } });
		for (const needle of [
			'<script',
			'onerror',
			'onclick',
			'javascript:',
			'<svg',
			'<math',
			'<iframe'
		]) {
			expect(body.toLowerCase(), needle).not.toContain(needle);
		}
	});
});
