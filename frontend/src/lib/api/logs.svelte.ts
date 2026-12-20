// A log stream over SSE, used for a server's console
// (GET /api/servers/{name}/logs) and the orchestrator's own log
// (GET /api/orchestrator/logs). Unlike the shared `sse` singleton this is per
// viewer: create one per open view and close() it on unmount. Both endpoints send:
//   begin {source, live}  — what the following lines come from: a container id,
//                           or the orchestrator's boot id
//   log   [LogLine, ...]  — a batch of lines, in order
//   end   {}              — no more lines (container exited, or a captured tail
//                           was sent); the stream stays closed until open()
// A stream from the same source as before (a reconnect, or the tail captured
// when a container went down) replaces that source's lines; a new source (a
// restart) keeps the previous run's lines above a divider.

export interface LogLine {
	stderr: boolean;
	time: string; // RFC3339Nano
	text: string;
}

export type LogEntry =
	| { id: number; kind: 'line'; stderr: boolean; time: string; text: string }
	| { id: number; kind: 'divider'; text: string };

// Strip ANSI escape sequences (colors, cursor moves) the console may emit.
const ANSI = /\x1b\[[0-9;?]*[ -/]*[@-~]/g;

// Docker stamps nanoseconds; Date only reliably parses milliseconds.
function clock(time: string): string {
	const d = new Date(time.replace(/(\.\d{3})\d+/, '$1'));
	return Number.isNaN(d.getTime()) ? '' : d.toLocaleTimeString([], { hour12: false });
}

export class LogStream {
	static readonly MAX_LINES = 5000;
	static readonly RECONNECT_MS = 3000;

	// Replaced wholesale on every batch (never mutated), so `raw` skips deep proxying.
	entries = $state.raw<LogEntry[]>([]);
	live = $state(false); // following a running source
	connected = $state(false);
	error = $state<string | null>(null);

	#url: string;
	#restartLabel: string;
	#es: EventSource | null = null;
	#source = ''; // source the newest lines belong to
	#seq = 0;
	#reconnectTimer: ReturnType<typeof setTimeout> | null = null;

	// restartLabel is the divider shown between one source's lines and the next.
	constructor(url: string, restartLabel: string) {
		this.#url = url;
		this.#restartLabel = restartLabel;
	}

	open() {
		this.#teardown();
		const es = new EventSource(this.#url);
		this.#es = es;

		es.addEventListener('open', () => {
			this.connected = true;
			this.error = null;
		});

		es.addEventListener('begin', (e) => {
			const { source, live } = JSON.parse((e as MessageEvent).data) as {
				source: string;
				live: boolean;
			};
			this.live = live;
			if (!source || source === this.#source) {
				this.entries = this.entries.slice(0, this.#segmentStart());
			} else if (this.entries.length > 0) {
				this.#append([{ id: this.#seq++, kind: 'divider', text: this.#restartLabel }]);
			}
			if (source) this.#source = source;
		});

		es.addEventListener('log', (e) => {
			const batch = JSON.parse((e as MessageEvent).data) as LogLine[];
			this.#append(
				batch.map((l) => ({
					id: this.#seq++,
					kind: 'line' as const,
					stderr: l.stderr,
					time: clock(l.time),
					text: l.text.replace(ANSI, '')
				}))
			);
		});

		es.addEventListener('end', () => {
			// Close before the server hangs up, or EventSource would auto-reconnect.
			this.#teardown();
			this.live = false;
		});

		es.addEventListener('error', () => {
			this.#teardown();
			this.live = false;
			this.error = 'disconnected (retrying)';
			this.#reconnectTimer = setTimeout(() => {
				this.#reconnectTimer = null;
				this.open();
			}, LogStream.RECONNECT_MS);
		});
	}

	close() {
		this.#teardown();
		this.live = false;
	}

	#teardown() {
		if (this.#reconnectTimer) {
			clearTimeout(this.#reconnectTimer);
			this.#reconnectTimer = null;
		}
		this.#es?.close();
		this.#es = null;
		this.connected = false;
	}

	// Index where the current source's lines start: just past the last divider.
	#segmentStart(): number {
		for (let i = this.entries.length - 1; i >= 0; i--) {
			if (this.entries[i].kind === 'divider') return i + 1;
		}
		return 0;
	}

	#append(more: LogEntry[]) {
		if (more.length === 0) return;
		const next = this.entries.concat(more);
		this.entries =
			next.length > LogStream.MAX_LINES ? next.slice(-LogStream.MAX_LINES) : next;
	}
}
