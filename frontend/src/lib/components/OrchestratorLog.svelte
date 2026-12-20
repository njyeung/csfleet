<script lang="ts">
	import { onMount } from 'svelte';
	import { LogStream } from '$lib/api/logs.svelte';
	import LogConsole from '$lib/components/LogConsole.svelte';

	// The orchestrator's own log. The stream never ends on its own: it follows
	// until the page closes, and reconnects (with a divider) after a restart.
	const stream = new LogStream('/api/orchestrator/logs', 'orchestrator restarted');

	onMount(() => {
		stream.open();
		return () => stream.close();
	});
</script>

<LogConsole title="Orchestrator log" {stream} />
