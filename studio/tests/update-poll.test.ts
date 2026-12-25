import { afterEach, expect, test, vi } from 'vitest';
import { pollUpdates } from '../src/lib/update-poll';

afterEach(() => {
	vi.useRealTimers();
	vi.unstubAllGlobals();
});

test('a late poll cannot overlap another read or undo an accepted update', async () => {
	vi.useFakeTimers();
	let finish!: (response: Response) => void;
	const request = vi.fn(
		() =>
			new Promise<Response>((resolve) => {
				finish = resolve;
			})
	);
	vi.stubGlobal('fetch', request);
	const receive = vi.fn();
	const disconnected = vi.fn();
	const stop = pollUpdates(true, receive, disconnected);
	await vi.advanceTimersByTimeAsync(12_000);
	expect(request).toHaveBeenCalledTimes(1);
	stop();
	finish(Response.json({ summary: { state: 'current' } }));
	await vi.advanceTimersByTimeAsync(6_000);
	expect(receive).not.toHaveBeenCalled();
	expect(disconnected).not.toHaveBeenCalled();
	expect(request).toHaveBeenCalledTimes(1);
});

test('a restart preserves the last update and the next poll can reconnect', async () => {
	vi.useFakeTimers();
	const request = vi
		.fn()
		.mockRejectedValueOnce(new Error('offline'))
		.mockResolvedValueOnce(Response.json({ summary: { state: 'updating' } }));
	vi.stubGlobal('fetch', request);
	const receive = vi.fn();
	const disconnected = vi.fn();
	const stop = pollUpdates(true, receive, disconnected);
	await vi.advanceTimersByTimeAsync(3_000);
	expect(disconnected).toHaveBeenCalledOnce();
	expect(receive).not.toHaveBeenCalled();
	await vi.advanceTimersByTimeAsync(3_000);
	expect(receive).toHaveBeenCalledWith({ summary: { state: 'updating' } });
	stop();
});
