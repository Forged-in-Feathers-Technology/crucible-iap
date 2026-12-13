<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
	import { renderMarkdown } from '$lib/markdown';

	interface Props {
		source: string | null | undefined;
	}

	const { source }: Props = $props();
</script>

<div class="prose prose-invert prose-sm max-w-none text-zinc-300">
	{@html renderMarkdown(source)}
</div>
