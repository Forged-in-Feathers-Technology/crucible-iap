// SPDX-License-Identifier: AGPL-3.0-or-later
import { request, requestRaw } from './base';

export interface PulumiPendingOperation {
	urn: string;
	type: string;
}

export interface PulumiStateStatus {
	exists: boolean;
	project?: string;
	name?: string;
	revision?: string;
	resource_count: number;
	pending_count: number;
	pending_operations?: PulumiPendingOperation[];
	invalid_checkpoint: boolean;
	capabilities: { acknowledge: boolean; transfer: boolean; adopt: boolean };
	decision?: {
		id: string;
		outcome: 'review_required' | 'missing_history' | 'corrupt' | 'unavailable';
		project: string;
		name: string;
		reason: string;
	};
	backend_switch?: {
		id: string;
		target_mode: 'managed' | 'external';
		run_id?: string;
		expected_revision: string;
		action: 'use_external' | 'use_managed' | 'use_existing';
	};
	unconfirmed_dispatch?: {
		run_id: string;
		expires_at: string;
		confirmable: boolean;
	};
}

export interface PulumiAdoptionReview {
	id: string;
	project: string;
	name: string;
	candidates?: { id: string; scoped: boolean; last_modified: string }[];
}

const path = (stackID: string, suffix = '') => `/stacks/${stackID}/pulumi-state${suffix}`;

const post = (stackID: string, suffix: string, body: object) =>
	request<void>(path(stackID, suffix), {
		method: 'POST',
		body: JSON.stringify(body)
	});

export const pulumiState = {
	status: (stackID: string) => request<PulumiStateStatus>(path(stackID)),
	adoption: (stackID: string) => request<PulumiAdoptionReview>(path(stackID, '/adoption')),

	clearPending: (stackID: string, revision: string) => post(stackID, '/acknowledge', { revision, clear_pending: true }),
	acceptLastCheckpoint: (stackID: string, revision: string) =>
		post(stackID, '/acknowledge', { revision, accept_last_checkpoint: true }),
	confirmAdoption: (stackID: string, requestID: string, candidateID: string) =>
		post(stackID, '/adoption/confirm', {
			request_id: requestID,
			candidate_id: candidateID
		}),
	startEmpty: (stackID: string, requestID: string) =>
		post(stackID, '/start-empty', { request_id: requestID, confirm: true }),
	approveSwitch: (stackID: string, requestID: string, action: string) =>
		post(stackID, '/backend-transition', { request_id: requestID, action }),
	confirmStopped: (stackID: string, runID: string) =>
		post(stackID, '/confirm-stopped', { run_id: runID, confirm_stopped: true }),

	// The checkpoint passes through as bytes; it is never parsed or stored here.
	download: async (stackID: string) => (await requestRaw(path(stackID, '/checkpoint'))).blob(),
	upload: async (stackID: string, project: string, name: string, file: Blob) => {
		const query = new URLSearchParams({ project, name });
		await requestRaw(path(stackID, `/checkpoint?${query}`), {
			method: 'PUT',
			body: file
		});
	}
};
