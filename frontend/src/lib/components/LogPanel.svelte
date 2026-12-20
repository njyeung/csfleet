<script lang="ts">
	import { untrack } from 'svelte';
	import { LogStream } from '$lib/api/logs.svelte';
	import LogConsole from '$lib/components/LogConsole.svelte';

	// A server's console. Mount under {#key name}: the stream is bound to one
	// server for its lifetime.
	let { name, phase }: { name: string; phase: string } = $props();

	const stream = new LogStream(
		`/api/servers/${encodeURIComponent(untrack(() => name))}/logs`,
		'container restarted'
	);

	// Reopen the stream only when the server settles into a state with something
	// to show: running (follow the live container) or stopped/crashed (the tail
	// captured when it went down). Transitional states keep the last value, so a
	// start doesn't drop the old output before the new container exists.
	const SETTLED = ['running', 'stopped', 'crashed'];
	let lastSettled: string | null = null;
	const settled = $derived.by(() => {
		if (SETTLED.includes(phase)) lastSettled = phase;
		return lastSettled;
	});

	$effect(() => {
		if (!settled) return;
		stream.open();
		return () => stream.close();
	});
</script>

<div class="mt-4">
	<LogConsole title="Console" {stream} />
</div>
