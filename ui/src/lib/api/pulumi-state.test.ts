// SPDX-License-Identifier: AGPL-3.0-or-later
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from './base';
import { pulumiState } from './pulumi-state';

function mockFetch(response: Response) {
	const fetch = vi.fn().mockResolvedValue(response);
	vi.stubGlobal('fetch', fetch);
	return fetch;
}

const sent = (fetch: ReturnType<typeof mockFetch>) => {
	const [url, init] = fetch.mock.calls[0];
	return { url, method: init.method, body: init.body };
};

afterEach(() => vi.unstubAllGlobals());

describe('pulumiState review payloads', () => {
	const cases: [string, () => Promise<unknown>, string, object][] = [
		['clear pending', () => pulumiState.clearPending('s', '7'), 'acknowledge', { revision: '7', clear_pending: true }],
		[
			'accept checkpoint',
			() => pulumiState.acceptLastCheckpoint('s', '7'),
			'acknowledge',
			{ revision: '7', accept_last_checkpoint: true }
		],
		[
			'adopt',
			() => pulumiState.confirmAdoption('s', 'r', 'c'),
			'adoption/confirm',
			{ request_id: 'r', candidate_id: 'c' }
		],
		['start empty', () => pulumiState.startEmpty('s', 'r'), 'start-empty', { request_id: 'r', confirm: true }],
		[
			'switch',
			() => pulumiState.approveSwitch('s', 'r', 'use_existing'),
			'backend-transition',
			{ request_id: 'r', action: 'use_existing' }
		],
		[
			'stopped',
			() => pulumiState.confirmStopped('s', 'run'),
			'confirm-stopped',
			{ run_id: 'run', confirm_stopped: true }
		]
	];

	it.each(cases)('%s', async (_name, call, route, body) => {
		const fetch = mockFetch(new Response(null, { status: 204 }));
		await call();
		expect(sent(fetch).url).toBe(`/api/v1/stacks/s/pulumi-state/${route}`);
		expect(sent(fetch).method).toBe('POST');
		expect(JSON.parse(sent(fetch).body)).toEqual(body);
	});

	it('reports a conflict with its status and message', async () => {
		mockFetch(new Response('{"error":"state changed"}', { status: 409 }));
		const error = await pulumiState.clearPending('s', '1').catch((e) => e);
		expect(error).toBeInstanceOf(ApiError);
		expect([error.status, error.message]).toEqual([409, 'state changed']);
	});
});

describe('pulumiState transfer', () => {
	const bytes = '{"version":3,  "deployment":{"big":12345678901234567890}}';

	it('downloads the response bytes unchanged', async () => {
		mockFetch(new Response(bytes, { status: 200 }));
		expect(await (await pulumiState.download('s')).text()).toBe(bytes);
	});

	it('uploads the selected file as it is, with encoded identifiers', async () => {
		const fetch = mockFetch(new Response(null, { status: 204 }));
		const file = new Blob([bytes]);
		await pulumiState.upload('s', 'my project', 'a&b', file);
		expect(sent(fetch).url).toBe('/api/v1/stacks/s/pulumi-state/checkpoint?project=my+project&name=a%26b');
		expect(sent(fetch).method).toBe('PUT');
		expect(sent(fetch).body).toBe(file);
	});
});
