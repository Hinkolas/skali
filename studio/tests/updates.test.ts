import { expect, test } from 'vitest';
import {
	commonVersion,
	tallyVersions,
	updatePresentation,
	updateSummary,
	updateTracker,
	type UpdateStatus
} from '../src/lib/types/updates';

test('incomplete and unknown updates cannot appear up to date', () => {
	for (const state of [
		'unknown',
		'not_checked',
		'no_release',
		'incomplete',
		'failed',
		'updating'
	] as const) {
		const status = {
			summary: {
				state,
				target_version: 'v0.1.0-alpha.4',
				action: state === 'incomplete' ? 'finish' : ''
			}
		} as UpdateStatus;
		const presentation = updatePresentation(status);
		expect(presentation.title).not.toBe('You are up to date');
		expect(presentation.tone).not.toBe('success');
		if (state === 'incomplete') expect(presentation.action).toBe('Finish update');
	}
});

test('an old daemon response remains renderable during a rolling update', () => {
	const summary = updateSummary({ installed: { version: 'v0.1.0-alpha.4' } } as UpdateStatus);
	expect(summary.state).toBe('unknown');
	expect(summary.action).toBe('');
	expect(summary.progress.percent).toBe(0);
	expect(summary.detail).toContain('rollout');
});

test('only a verified current cluster has a success label', () => {
	expect(
		updatePresentation({ summary: { state: 'current', action: '' } } as UpdateStatus)
	).toMatchObject({ title: 'You are up to date', tone: 'success' });
	expect(updatePresentation({} as UpdateStatus).tone).toBe('neutral');
});

test('tallyVersions names one version or spells out a split', () => {
	expect(tallyVersions(['v1', 'v1', 'v1'])).toBe('v1');
	expect(tallyVersions(['v2', 'v1', 'v2'])).toBe('2 on v2 · 1 on v1');
	expect(tallyVersions(['v1', undefined])).toBe('v1 · 1 not reported');
	expect(tallyVersions([undefined])).toBe('not reported');
});

test('commonVersion picks the most reported version', () => {
	expect(commonVersion(['v1', 'v2', 'v2'])).toBe('v2');
	expect(commonVersion([undefined])).toBeUndefined();
});

test('older daemons show the next node between tasks and then the platform', () => {
	const status = {
		summary: { state: 'updating', progress: { phase: 'Updating nodes' } },
		operation: {
			phase: 'upgrading-nodes',
			steps: [
				{ node: 'cp-1', phase: 'complete' },
				{ node: 'worker-2', phase: 'pending' }
			]
		}
	} as UpdateStatus;
	expect(updateTracker(status).activity).toBe('Next up is worker-2 (node 2 of 2).');
	status.operation!.steps[1].phase = 'complete';
	expect(updateTracker(status).index).toBe(1);
	expect(updateTracker(status).phase).toBe('Updating platform');
	status.operation!.phase = 'activating-topology';
	expect(updateTracker(status).activity).toContain('platform');
	status.operation!.phase = 'failed';
	expect(updateTracker(status).index).toBe(1);
});

test('server progress explains migrations and keeps verification failures on the right stage', () => {
	const status = {
		summary: {
			state: 'updating',
			progress: { phase: 'Platform migration', stage: 'platform', activity: 'Moving data' }
		},
		operation: { phase: 'reconciling-platform', steps: [] }
	} as unknown as UpdateStatus;
	expect(updateTracker(status)).toMatchObject({ index: 1, activity: 'Moving data' });
	status.operation!.phase = 'failed';
	status.operation!.error = 'Waiting for cp-1';
	status.summary.state = 'failed';
	status.summary.progress.stage = 'verify';
	expect(updateTracker(status)).toMatchObject({ index: 2, activity: 'Waiting for cp-1' });
});

test('disruptive updates always ask for review, including a retry from an older daemon', () => {
	for (const action of ['update', 'finish', 'retry'] as const) {
		const status = {
			summary: {
				state: action === 'retry' ? 'failed' : 'available',
				action,
				approval: { title: 'Move images', detail: 'Writes pause', token: 'release' }
			}
		} as UpdateStatus;
		expect(updatePresentation(status).action).toBe('Review update');
	}
});
