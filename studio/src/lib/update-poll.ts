import { api } from '#lib/api/client.ts';
import type { UpdateStatus } from '#lib/types/updates.ts';

// Schedule after the previous request settles. The effect's cleanup also
// invalidates late responses when a mutation starts or the page changes.
export function pollUpdates(
	fast: boolean,
	receive: (status: UpdateStatus) => void,
	disconnected: () => void
) {
	const delay = fast ? 3_000 : 60_000;
	let cancelled = false;
	let timer: ReturnType<typeof setTimeout>;
	const refresh = async () => {
		try {
			const fresh = await api.get<UpdateStatus>('/v1/system/updates');
			if (!cancelled) receive(fresh);
		} catch {
			if (!cancelled) disconnected();
		} finally {
			if (!cancelled) timer = setTimeout(refresh, delay);
		}
	};
	timer = setTimeout(refresh, delay);
	return () => {
		cancelled = true;
		clearTimeout(timer);
	};
}
