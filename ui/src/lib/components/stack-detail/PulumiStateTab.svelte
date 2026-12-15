<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
	import { untrack } from 'svelte';
	import { pulumiState, ApiError, type PulumiAdoptionReview, type PulumiStateStatus } from '$lib/api/client';
	import TypedConfirmModal from '$lib/components/TypedConfirmModal.svelte';
	import { toast } from '$lib/stores/toasts.svelte';

	interface Props {
		stackId: string;
		stackName: string;
	}

	const { stackId, stackName }: Props = $props();

	interface Action {
		title: string;
		message: string;
		warning: string;
		label: string;
		done: string;
		run: () => Promise<void>;
	}

	let status = $state<PulumiStateStatus | null>(null);
	let review = $state<PulumiAdoptionReview | null>(null);
	let error = $state('');
	let action = $state<Action | null>(null);
	let busy = $state(false);
	let project = $state('');
	let name = $state('');
	let files = $state<FileList | undefined>();
	let sequence = 0;

	// A response for an earlier stack, or an earlier load, is dropped.
	async function load(id: string) {
		const mine = ++sequence;
		error = '';
		try {
			const next = await pulumiState.status(id);
			const found =
				next.capabilities.adopt && next.decision?.outcome === 'review_required' ? await pulumiState.adoption(id) : null;
			if (mine !== sequence) return;
			status = next;
			review = found;
			project ||= next.project ?? next.decision?.project ?? '';
			name ||= next.name ?? next.decision?.name ?? '';
		} catch (e) {
			if (mine === sequence) error = (e as Error).message;
		}
	}

	$effect(() => {
		const id = stackId;
		untrack(() => {
			status = null;
			review = null;
			action = null;
			project = '';
			name = '';
			files = undefined;
			load(id);
		});
	});

	// Every change is confirmed once; a conflict reloads so it must be reviewed again.
	async function confirm() {
		if (!action) return;
		const { run, done } = action;
		const id = stackId;
		busy = true;
		try {
			await run();
			toast.success(done);
		} catch (e) {
			const conflict = e instanceof ApiError && e.status === 409;
			toast.error((e as Error).message + (conflict ? ' — review the current state and confirm again' : ''));
		} finally {
			busy = false;
			action = null;
			if (id === stackId) await load(id);
		}
	}

	async function download() {
		try {
			const url = URL.createObjectURL(await pulumiState.download(stackId));
			const link = document.createElement('a');
			link.href = url;
			link.download = `pulumi-stack-${stackId}.json`;
			link.click();
			URL.revokeObjectURL(url);
		} catch (e) {
			toast.error((e as Error).message);
		}
	}

	function askUpload() {
		const file = files?.[0];
		if (!file) return;
		const id = stackId;
		const target = { project: project.trim(), name: name.trim() };
		action = {
			title: 'Upload Pulumi state',
			message: `Store ${file.name} as the state of ${target.project}/${target.name}.`,
			warning:
				'Runs will use this state. It must come from "pulumi stack export" without --show-secrets, and the stack keeps its original passphrase.',
			label: 'Upload state',
			done: 'State uploaded',
			run: () => pulumiState.upload(id, target.project, target.name, file)
		};
	}

	const switchText = {
		use_external: 'Use the external backend set in PULUMI_BACKEND_URL. Crucible keeps its copy of the state.',
		use_managed: 'Let Crucible hold the state for this stack.',
		use_existing:
			'Return to the state Crucible kept. If the external backend changed it since, that copy is out of date.'
	};
	const button =
		'border border-zinc-700 hover:border-zinc-500 text-zinc-200 text-sm px-3 py-1.5 rounded-lg transition-colors disabled:opacity-40';
	const card = 'border rounded-xl p-4 space-y-2 text-sm';
</script>

<section class="space-y-3">
	<h2 class="text-sm font-medium text-zinc-400 uppercase tracking-wide">Pulumi state</h2>

	{#if error}
		<p class="text-red-500 text-sm">Failed to load state: {error}</p>
	{:else if !status}
		<p class="text-zinc-600 text-sm">Loading…</p>
	{:else}
		{@const caps = status.capabilities}
		{#if status.exists}
			<p class="text-sm text-zinc-300">
				<span class="font-mono">{status.project}/{status.name}</span> · revision {status.revision} ·
				{status.resource_count} resource{status.resource_count === 1 ? '' : 's'}
			</p>
		{:else}
			<p class="text-zinc-600 text-sm">Crucible holds no state for this stack yet.</p>
		{/if}

		{#if status.invalid_checkpoint}
			<div class="{card} border-red-900 bg-red-950/40 text-red-300">
				<p>
					The last checkpoint from a run was rejected as invalid. Applies are blocked. Check your cloud account for
					resources that the last usable checkpoint does not list.
				</p>
				{#if caps.acknowledge}
					<button
						type="button"
						class={button}
						onclick={() => {
							const id = stackId;
							const revision = status!.revision!;
							action = {
								title: 'Use the last usable checkpoint',
								message: 'Accept that the newest changes may be missing from state.',
								warning: 'Check the cloud for orphaned resources, then run a new preview.',
								label: 'Accept checkpoint',
								done: 'Checkpoint accepted — run a new preview',
								run: () => pulumiState.acceptLastCheckpoint(id, revision)
							};
						}}>Review and accept</button
					>
				{/if}
			</div>
		{/if}

		{#if status.pending_count > 0}
			<div class="{card} border-orange-900 bg-orange-950/30 text-orange-200">
				<p>
					{status.pending_count} operation{status.pending_count === 1 ? ' was' : 's were'} interrupted. Applies and destroys
					are blocked until acknowledged; previews still work.
				</p>
				{#if status.pending_operations}
					<ul class="font-mono text-xs space-y-1 break-all">
						{#each status.pending_operations as op (op.urn + op.type)}
							<li>{op.type}: {op.urn}</li>
						{/each}
					</ul>
				{/if}
				{#if caps.acknowledge}
					<button
						type="button"
						class={button}
						onclick={() => {
							const id = stackId;
							const revision = status!.revision!;
							action = {
								title: 'Acknowledge interrupted operations',
								message: 'Remove the pending markers from state. Nothing in your cloud is changed.',
								warning:
									'Check the cloud for orphaned resources and import or delete them yourself, then run a new preview.',
								label: 'Acknowledge',
								done: 'Acknowledged — run a new preview',
								run: () => pulumiState.clearPending(id, revision)
							};
						}}>Acknowledge</button
					>
				{/if}
			</div>
		{/if}

		{#if status.decision}
			{@const decision = status.decision}
			<div class="{card} border-orange-900 bg-orange-950/30 text-orange-200">
				<p>{decision.reason}</p>
				<p class="font-mono text-xs">{decision.project}/{decision.name}</p>
				{#if decision.outcome === 'corrupt' || decision.outcome === 'unavailable'}
					<p>This cannot be adopted. Repair the old state object or storage access, then start a new run.</p>
				{:else if decision.outcome === 'review_required'}
					{#if review?.candidates}
						{#each review.candidates as candidate (candidate.id)}
							<div class="flex items-center justify-between gap-3">
								<span>
									{candidate.scoped ? 'Project-scoped' : 'Unscoped'} state, last changed
									{new Date(candidate.last_modified).toLocaleString()}
								</span>
								<button
									type="button"
									class={button}
									onclick={() => {
										const id = stackId;
										const requestID = review!.id;
										action = {
											title: 'Adopt old Pulumi state',
											message: 'Copy this checkpoint into Crucible. The original is not changed.',
											warning:
												'The old bucket is shared. Confirm that this state belongs to this stack; it may contain another team’s resources.',
											label: 'Adopt state',
											done: 'State adopted',
											run: () => pulumiState.confirmAdoption(id, requestID, candidate.id)
										};
									}}>Adopt</button
								>
							</div>
						{/each}
					{:else}
						<p>An instance admin must review this.</p>
					{/if}
				{:else if caps.transfer}
					<button
						type="button"
						class={button}
						onclick={() => {
							const id = stackId;
							action = {
								title: 'Start with empty state',
								message: 'Allow the next run to create new, empty state for this stack.',
								warning:
									'Resources from earlier runs will not be tracked and may be created a second time. Upload an export instead if you have one.',
								label: 'Start empty',
								done: 'Approved — start a new run',
								run: () => pulumiState.startEmpty(id, decision.id)
							};
						}}>Start empty</button
					>
				{/if}
			</div>
		{/if}

		{#if status.backend_switch}
			{@const change = status.backend_switch}
			<div class="{card} border-orange-900 bg-orange-950/30 text-orange-200">
				<p>A run is waiting for a state backend change. {switchText[change.action]}</p>
				<button
					type="button"
					class={button}
					onclick={() => {
						const id = stackId;
						action = {
							title: 'Approve backend change',
							message: switchText[change.action],
							warning: 'State is not copied between backends. Run a new preview after approving.',
							label: 'Approve change',
							done: 'Approved — start a new run',
							run: () => pulumiState.approveSwitch(id, change.id, change.action)
						};
					}}>Approve</button
				>
			</div>
		{/if}

		{#if status.unconfirmed_dispatch}
			{@const dispatch = status.unconfirmed_dispatch}
			<div class="{card} border-red-900 bg-red-950/40 text-red-300">
				<p>
					An apply against the external backend (<a class="underline" href={`/runs/${dispatch.run_id}`}>run</a>) has not
					been confirmed as stopped. State changes are blocked.
				</p>
				{#if dispatch.confirmable}
					<button
						type="button"
						class={button}
						onclick={() => {
							const id = stackId;
							action = {
								title: 'Confirm the apply has stopped',
								message: 'You have checked the runner host and the apply is no longer running.',
								warning: 'If it is still running, two writers can corrupt your state.',
								label: 'It has stopped',
								done: 'Recorded',
								run: () => pulumiState.confirmStopped(id, dispatch.run_id)
							};
						}}>I have checked it stopped</button
					>
				{:else}
					<p>You can confirm this after {new Date(dispatch.expires_at).toLocaleString()}.</p>
				{/if}
			</div>
		{/if}

		{#if caps.transfer}
			<div class="{card} border-zinc-800 text-zinc-300">
				{#if status.exists && status.revision !== '0'}
					<p class="text-zinc-500 text-xs">
						The download contains every output and encrypted secret. Keep it safe. Downloads are audited.
					</p>
					<button type="button" class={button} onclick={download}>Download state</button>
				{:else}
					<p class="text-zinc-500 text-xs">
						Moving from another backend? Upload a <code>pulumi stack export</code> file. The stack keeps its original
						<code>PULUMI_CONFIG_PASSPHRASE</code>.
					</p>
					<div class="flex flex-wrap items-center gap-2">
						<input class="field-input w-44" aria-label="Pulumi project" placeholder="Project" bind:value={project} />
						<input class="field-input w-44" aria-label="Pulumi stack name" placeholder="Stack name" bind:value={name} />
						<input type="file" accept="application/json,.json" aria-label="Export file" bind:files />
						<button
							type="button"
							class={button}
							disabled={!project.trim() || !name.trim() || !files?.length}
							onclick={askUpload}>Upload</button
						>
					</div>
				{/if}
			</div>
		{/if}
	{/if}
</section>

<TypedConfirmModal
	open={action !== null}
	title={action?.title ?? ''}
	message={action?.message ?? ''}
	warning={action?.warning ?? ''}
	expected={stackName}
	confirmLabel={action?.label ?? ''}
	confirming={busy}
	onConfirm={confirm}
	onCancel={() => (action = null)}
/>
