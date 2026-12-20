<script lang="ts">
	import { untrack } from 'svelte';
	import type { LogStream } from '$lib/api/logs.svelte';
	import { ArrowDownToLine } from '@lucide/svelte';

	// Renders a LogStream; the caller owns opening and closing it.
	let { title, stream }: { title: string; stream: LogStream } = $props();

	// Follow the bottom while the user is there; scrolling up pauses it.
	let viewport = $state<HTMLDivElement>();
	let pinned = $state(true);

	function onscroll() {
		if (!viewport) return;
		pinned = viewport.scrollTop + viewport.clientHeight >= viewport.scrollHeight - 8;
	}

	function jumpToLatest() {
		if (!viewport) return;
		viewport.scrollTop = viewport.scrollHeight;
		pinned = true;
	}

	$effect(() => {
		void stream.entries; // re-run after each batch lands in the DOM
		if (viewport && untrack(() => pinned)) viewport.scrollTop = viewport.scrollHeight;
	});

	const status = $derived(
		stream.live ? 'live' : stream.error ? stream.error : stream.entries.length ? 'last run' : ''
	);
</script>

<section class="rounded border border-neutral-700 bg-neutral-800">
	<header class="flex items-center gap-3 border-b border-neutral-700 px-4 py-2">
		<h2 class="text-xs font-semibold uppercase tracking-wide text-neutral-500">{title}</h2>
		{#if status}
			<span class="flex items-center gap-1.5 text-xs text-neutral-500">
				{#if stream.live}
					<span class="size-1.5 rounded-full bg-green-400"></span>
				{/if}
				{status}
			</span>
		{/if}
		{#if !pinned}
			<button
				type="button"
				onclick={jumpToLatest}
				class="ml-auto flex items-center gap-1 rounded border border-neutral-600 px-2 py-0.5 text-xs text-neutral-300 hover:bg-neutral-700"
			>
				<ArrowDownToLine size={12} /> Latest
			</button>
		{/if}
	</header>

	<div
		bind:this={viewport}
		{onscroll}
		class="h-96 overflow-y-auto bg-neutral-950 px-3 py-2 font-mono text-xs leading-5"
	>
		{#each stream.entries as entry (entry.id)}
			{#if entry.kind === 'divider'}
				<div class="my-1 flex items-center gap-2 text-neutral-600">
					<span class="h-px flex-1 bg-neutral-800"></span>
					{entry.text}
					<span class="h-px flex-1 bg-neutral-800"></span>
				</div>
			{:else}
				<div class="flex gap-3 whitespace-pre-wrap break-all">
					<span class="shrink-0 select-none text-neutral-600">{entry.time}</span>
					<span class={entry.stderr ? 'text-red-400' : 'text-neutral-300'}>{entry.text}</span>
				</div>
			{/if}
		{:else}
			<p class="text-neutral-600">No output yet.</p>
		{/each}
	</div>
</section>
