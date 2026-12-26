<script lang="ts">
	import { pollUpdates } from '#lib/update-poll.ts';
	import { untrack } from 'svelte';
	import { refreshAll } from '$app/navigation';
	import { updated } from '$app/state';
	import ArrowDownToLine from '@lucide/svelte/icons/arrow-down-to-line';
	import ArrowRight from '@lucide/svelte/icons/arrow-right';
	import Check from '@lucide/svelte/icons/check';
	import CircleCheck from '@lucide/svelte/icons/circle-check';
	import CircleDashed from '@lucide/svelte/icons/circle-dashed';
	import CircleHelp from '@lucide/svelte/icons/circle-help';
	import CloudOff from '@lucide/svelte/icons/cloud-off';
	import ExternalLink from '@lucide/svelte/icons/external-link';
	import LoaderCircle from '@lucide/svelte/icons/loader-circle';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';
	import TriangleAlert from '@lucide/svelte/icons/triangle-alert';
	import type { Component } from 'svelte';
	import { api, ApiError } from '#lib/api/client.ts';
	import { formatDateTime, relativeTime } from '#lib/format.ts';
	import { dialog } from '#lib/stores/dialog.svelte.ts';
	import { sidepanel } from '#lib/stores/sidepanel.svelte.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';
	import PageHeader from '#lib/components/shell/PageHeader.svelte';
	import Button from '#lib/components/ui/Button.svelte';
	import Card from '#lib/components/ui/Card.svelte';
	import KeyValueRow from '#lib/components/ui/KeyValueRow.svelte';
	import Pill from '#lib/components/ui/Pill.svelte';
	import ProgressBar from '#lib/components/ui/ProgressBar.svelte';
	import Toggle from '#lib/components/ui/Toggle.svelte';
	import UpdateDetailsPanel from '#lib/components/system/UpdateDetailsPanel.svelte';
	import {
		FEED_ERROR_HINT,
		FEED_ERROR_TITLE,
		commonVersion,
		tallyVersions,
		type UpdateChannel,
		type UpdateStatus,
		updatePresentation,
		updateTracker,
		updateSummary
	} from '#lib/types/updates.ts';
	import type { PageData } from './$types';

	let { data }: { data: PageData } = $props();

	// Seeded from the route load, then overwritten by polling: every 3s
	// while an update runs (the control plane itself restarts mid-way, so a
	// failed fetch keeps the last document and says so), once a minute
	// otherwise. A navigation reseeds it.
	let status = $derived<UpdateStatus>(data.status);
	let disconnected = $state(false);
	let busy = $state<'scan' | 'apply' | 'resume' | 'settings' | null>(null);

	const operation = $derived(status.operation);
	const summary = $derived(updateSummary(status));
	const kind = $derived(summary.state);
	const running = $derived(kind === 'updating');
	const presentation = $derived(updatePresentation(status));
	const progress = $derived(summary.progress);

	$effect(() => {
		// A slow request must never overwrite a later poll or an accepted update.
		if (busy) return;
		return pollUpdates(
			running || disconnected,
			(fresh) => {
				status = fresh;
				disconnected = false;
				if (running) void updated.check();
			},
			() => {
				disconnected = true;
			}
		);
	});

	// The update replaces skalid, and with it the Studio this tab runs.
	// While a run is active the bundle check rides along with the status
	// poll (the shell's own poll is a minute apart); once the run the
	// operator watched settles and the bundle did change, reload so the
	// page that shows the new release is the new release. Nothing on this
	// page holds unsaved input, so the reload loses nothing.
	let watched = false;
	$effect(() => {
		if (running) {
			watched = true;
			return;
		}
		if (!watched) return;
		watched = false;
		untrack(() => {
			void updated.check().then((changed) => {
				if (changed) window.location.reload();
			});
		});
	});

	// The side panel shows the per-node picture. While it is open, every
	// fresh status document is pushed into it; the store keeps the same
	// component instance, so this is an in-place prop update.
	const PANEL_OPTIONS = { label: 'Update details', width: 'w-[440px]' };
	function openDetails(focusNode?: string) {
		sidepanel.open(UpdateDetailsPanel, { status, focusNode }, PANEL_OPTIONS);
	}
	$effect(() => {
		const fresh = status;
		untrack(() => {
			if (sidepanel.current?.component === UpdateDetailsPanel) {
				sidepanel.open(UpdateDetailsPanel, { status: fresh }, PANEL_OPTIONS);
			}
		});
	});

	// The last scan failed: worded by kind, shown above every branch so it
	// is not hidden behind a release an earlier scan found.
	const feedFailure = $derived.by(() => {
		if (!status.last_error) return null;
		const kind = status.last_error_kind;
		return {
			offline: kind === 'offline' || kind === 'unavailable',
			title: kind ? FEED_ERROR_TITLE[kind] : 'Could not check for updates',
			hint: kind ? FEED_ERROR_HINT[kind] : 'The last check did not complete.'
		};
	});

	const updateTitle = $derived.by(() => {
		if (!status.managed) return status.reason ?? 'not manageable from the Studio';
		if (!status.manageable) return status.reason ?? 'the cluster cannot take an update right now';
		return undefined;
	});
	const canUpdate = $derived(
		status.managed && (status.manageable || summary.action === 'retry') && summary.action !== ''
	);

	// The hero: one glyph, one sentence, one action per state.
	type Tone = 'success' | 'accent' | 'warning' | 'danger' | 'neutral';
	const hero = $derived.by((): { icon: Component; tone: Tone; spin?: boolean; sub: string } => {
		const checked = status.last_checked_at
			? `checked ${relativeTime(status.last_checked_at)}`
			: 'never checked';
		switch (kind) {
			case 'current':
				return {
					icon: CircleCheck,
					tone: 'success',
					sub: `Skali ${summary.converged_version ?? ''} · ${checked}`
				};
			case 'available':
				return {
					icon: ArrowDownToLine,
					tone: 'accent',
					sub: `you are on ${summary.converged_version ?? 'an older release'} · ${checked}`
				};
			case 'updating':
				return {
					icon: RefreshCw,
					tone: 'accent',
					spin: true,
					sub: operation
						? `started ${relativeTime(operation.started_at)}${operation.from_version ? ` from ${operation.from_version}` : ''}`
						: 'starting'
				};
			case 'failed':
				return {
					icon: TriangleAlert,
					tone: 'danger',
					sub: operation
						? `stopped ${relativeTime(operation.updated_at)} · started ${relativeTime(operation.started_at)}`
						: 'a step did not complete'
				};
			case 'incomplete':
				return {
					icon: TriangleAlert,
					tone: 'warning',
					sub: `components disagree on the release · finishing brings every node to ${summary.target_version}`
				};
			case 'not_checked':
				return {
					icon: CircleDashed,
					tone: 'neutral',
					sub: 'check now to see whether a newer release exists'
				};
			case 'no_release':
				return {
					icon: CircleDashed,
					tone: 'neutral',
					sub: `nothing published on the ${status.channel} channel yet · ${checked}`
				};
			default:
				return { icon: CircleHelp, tone: 'neutral', sub: summary.detail ?? checked };
		}
	});
	const toneTile: Record<Tone, string> = {
		success: 'bg-status-success/12 text-status-success',
		accent: 'bg-accent/12 text-accent-light',
		warning: 'bg-status-warning/12 text-status-warning',
		danger: 'bg-status-danger/12 text-status-danger',
		neutral: 'bg-white/6 text-text-tertiary'
	};

	// What an available release changes, from what the nodes report today.
	const servers = $derived(status.nodes.filter((n) => n.role === 'server').length);
	const workers = $derived(status.nodes.length - servers);
	const currentK3s = $derived(commonVersion(status.nodes.map((n) => n.k3s_version)));
	const k3sChanges = $derived(
		!!status.latest?.k3s && !!currentK3s && status.latest.k3s !== currentK3s
	);

	// Cluster card: one line per component, mixed versions spelled out.
	const agentVersions = $derived(tallyVersions(status.nodes.map((n) => n.agent_version)));
	const coordinatorVersions = $derived(
		tallyVersions(status.nodes.filter((n) => n.role === 'server').map((n) => n.coordinator_version))
	);
	const k3sVersions = $derived(tallyVersions(status.nodes.map((n) => n.k3s_version)));

	// The update walks three stages: every node, then the platform, then a
	// verification pass. Which one is active follows the coordinator phase.
	const tracker = $derived(updateTracker(status));
	const stageIndex = $derived(tracker.index);
	const failedStep = $derived(tracker.failed);
	const stages = $derived([
		{ label: 'Nodes', sub: `${tracker.completed} of ${operation?.steps.length ?? 0} complete` },
		{ label: 'Platform', sub: 'skalid and Studio' },
		{ label: 'Verify', sub: 'Cluster health and versions' }
	]);

	function describeError(err: unknown, fallback: string) {
		return err instanceof ApiError ? err.message : fallback;
	}

	// A scan that reaches the daemon but not the feed is not a success: the
	// toast takes the failure's tone and title, the notice above carries
	// the detail.
	async function scan() {
		busy = 'scan';
		const id = toast.loading('Checking for updates');
		try {
			status = await api.post<UpdateStatus>('/v1/system/updates/scan');
			disconnected = false;
			if (status.last_error) {
				toast.update(id, {
					variant: 'warning',
					title: status.last_error_kind
						? FEED_ERROR_TITLE[status.last_error_kind]
						: 'Could not check for updates'
				});
			} else {
				toast.update(id, {
					variant: 'success',
					title: updatePresentation(status).title
				});
			}
			await refreshAll();
		} catch (err) {
			toast.update(id, {
				variant: 'error',
				title: describeError(err, 'Could not check for updates')
			});
		} finally {
			busy = null;
		}
	}

	async function apply() {
		// Keep the acknowledgement bound to the exact release or retry shown
		// in the dialog, even if a status refresh arrives while it is open.
		const { target_version: target, approval, action } = summary;
		const retry = action === 'retry';
		if (!target) return;
		if (!retry || approval) {
			const confirmed = await dialog.confirm({
				variant: 'danger',
				title: `${action === 'finish' ? 'Finish update to' : retry ? 'Retry update to' : 'Update to'} ${target}?`,
				description: approval
					? `${approval.title}. ${approval.detail} The control plane also restarts during the update.`
					: 'Every node moves to the new release one at a time, servers first, and the control plane restarts. Studio may briefly disconnect. You can close this page and return to check progress.',
				confirmLabel: approval ? 'Approve migration and update' : presentation.action
			});
			if (!confirmed) return;
		}
		busy = retry ? 'resume' : 'apply';
		try {
			const acknowledgement = approval ? { approval: approval.token } : undefined;
			status = retry
				? await api.post<UpdateStatus>('/v1/system/updates/resume', acknowledgement)
				: await api.post<UpdateStatus>('/v1/system/updates/apply', {
						version: target,
						...acknowledgement
					});
			disconnected = false;
			toast.success(retry ? 'Update resumed' : `Updating to ${target}`);
		} catch (err) {
			toast.error(
				describeError(err, retry ? 'Could not resume the update' : 'Could not start the update')
			);
		} finally {
			busy = null;
		}
	}

	async function saveSettings(channel: UpdateChannel, autoUpdate: boolean) {
		busy = 'settings';
		try {
			status = await api.put<UpdateStatus>('/v1/system/updates/settings', {
				channel,
				auto_update: autoUpdate
			});
			disconnected = false;
			await refreshAll();
		} catch (err) {
			toast.error(describeError(err, 'Could not save the update settings'));
		} finally {
			busy = null;
		}
	}
</script>

<svelte:head>
	<title>Updates — Skali</title>
</svelte:head>

<PageHeader title="Software update">
	{#snippet subtitle()}
		<span>One release for the platform and every node</span>
	{/snippet}
	{#snippet actions()}
		<Button variant="secondary" onclick={() => openDetails()}>Details</Button>
	{/snippet}
</PageHeader>

<div class="grid grid-cols-1 gap-3.5 pb-6 @4xl:grid-cols-2">
	{#if disconnected}
		<p class="text-status-warning flex items-center gap-2 text-md @4xl:col-span-2" role="status">
			<LoaderCircle class="size-4 animate-spin" />
			Reconnecting to the platform. An accepted update continues in the background.
		</p>
	{/if}
	{#if feedFailure}
		<div
			class="border-status-warning/25 bg-status-warning/10 flex items-start gap-3 rounded-[13px] border p-4 @4xl:col-span-2"
			role="status"
		>
			<span class="text-status-warning mt-0.5 flex-none">
				{#if feedFailure.offline}<CloudOff size={17} />{:else}<TriangleAlert size={17} />{/if}
			</span>
			<div class="min-w-0">
				<p class="text-status-warning text-md font-medium">{feedFailure.title}</p>
				<p class="text-text-muted mt-1 text-md">{feedFailure.hint}</p>
				<button
					class="text-accent-nav mt-2 cursor-pointer text-md underline underline-offset-4"
					onclick={() => openDetails()}>View details</button
				>
			</div>
		</div>
	{/if}

	<!-- The hero: glyph, sentence, action. Below it, whichever block the
	     state calls for: what the release brings, or how the update is going. -->
	<Card class="p-5 @4xl:col-span-2">
		<div class="flex flex-col items-start gap-4 sm:flex-row sm:items-center">
			{#snippet glyph()}
				{@const Icon = hero.icon}
				<Icon size={22} strokeWidth={1.75} class={hero.spin ? 'animate-spin' : ''} />
			{/snippet}
			<div class="grid size-11.5 flex-none place-items-center rounded-[13px] {toneTile[hero.tone]}">
				{@render glyph()}
			</div>
			<div class="min-w-0 flex-1">
				<h2 class="text-text-primary text-xl font-semibold">{presentation.title}</h2>
				<p class="text-text-muted mt-0.5 text-md">{hero.sub}</p>
			</div>
			<div class="flex flex-none items-center gap-2">
				{#if summary.action}
					{#if summary.action === 'update'}
						<Button variant="ghost" onclick={scan} busy={busy === 'scan'} disabled={busy != null}>
							Check again
						</Button>
					{/if}
					<Button
						variant="primary"
						onclick={apply}
						busy={busy === 'apply' || busy === 'resume'}
						disabled={busy != null || !canUpdate}
						title={summary.action === 'retry' ? 'Continue the remaining update steps' : updateTitle}
					>
						{presentation.action}
					</Button>
				{:else if !running}
					<Button variant="secondary" onclick={scan} busy={busy === 'scan'} disabled={busy != null}>
						Check for updates
					</Button>
				{/if}
			</div>
		</div>

		{#if status.registry_cleanup}
			{@const cleanup = status.registry_cleanup}
			<div class="border-border-subtle mt-4 border-t pt-4 text-md" role="status">
				<p class="font-medium" class:text-status-warning={cleanup.state === 'blocked'}>
					Registry storage · {cleanup.node}
					{#if cleanup.state === 'blocked'}
						· Cleanup blocked
					{:else if cleanup.scheduled_at}
						· Cleanup scheduled for {formatDateTime(cleanup.scheduled_at)}
					{:else if cleanup.retired_at}
						· Removed {formatDateTime(cleanup.retired_at)}
					{/if}
				</p>
				<p class="text-text-muted mt-1">{cleanup.detail}</p>
			</div>
		{/if}

		{#if summary.approval}
			<div
				class="border-status-warning/25 bg-status-warning/10 mt-4 flex items-start gap-3 rounded-[13px] border p-4"
				role="status"
			>
				<TriangleAlert size={17} class="text-status-warning mt-0.5 flex-none" />
				<div>
					<p class="text-status-warning text-md font-medium">
						{summary.approval.title} · Approval required
					</p>
					<p class="text-text-muted mt-1 text-md">{summary.approval.detail}</p>
					{#if status.auto_update}
						<p class="text-text-muted mt-1 text-md">
							Automatic installation is waiting for your approval.
						</p>
					{/if}
				</div>
			</div>
		{/if}

		<!-- The reason updating is unavailable often is the status detail
		     itself; say it once. -->
		{#if updateTitle && !running && summary.action !== 'retry' && updateTitle !== summary.detail && updateTitle !== hero.sub}
			<p class="text-text-muted mt-3 text-md">{updateTitle}</p>
		{/if}

		{#if kind === 'available' && status.latest}
			{@const release = status.latest}
			<div class="border-border-subtle mt-5 border-t pt-5">
				<div class="flex flex-wrap items-baseline gap-x-2.5 gap-y-1">
					<h3 class="font-mono text-text-primary text-lg font-semibold">{release.version}</h3>
					{#if release.prerelease}<Pill text="prerelease" tone="warning" />{/if}
					<span class="text-text-muted text-md">
						published {formatDateTime(release.published_at)} · {status.channel} channel
					</span>
					{#if release.url}
						<!-- eslint-disable svelte/no-navigation-without-resolve -- external release page -->
						<a
							href={release.url}
							target="_blank"
							rel="noreferrer"
							class="text-accent-nav ml-auto inline-flex items-center gap-1 text-md hover:underline"
						>
							Release notes <ExternalLink size={13} />
						</a>
						<!-- eslint-enable svelte/no-navigation-without-resolve -->
					{/if}
				</div>
				<div class="mt-3.5 grid grid-cols-1 gap-2.5 @xl:grid-cols-3">
					<div class="rounded-[11px] bg-white/3 px-3.5 py-3">
						<div class="text-text-faint text-xs font-semibold tracking-wider uppercase">
							Platform
						</div>
						<div
							class="font-mono text-text-secondary mt-1.5 flex flex-wrap items-center gap-1.5 text-md"
						>
							<span class="text-text-faint">{summary.converged_version ?? 'mixed'}</span>
							<span class="inline-flex items-center gap-1.5 whitespace-nowrap">
								<ArrowRight size={12} class="text-text-ghost" />
								<span class="text-text-primary">{release.version}</span>
							</span>
						</div>
						<div class="text-text-muted mt-1 text-sm">skalid, Studio, host agents</div>
					</div>
					<div class="rounded-[11px] bg-white/3 px-3.5 py-3">
						<div class="text-text-faint text-xs font-semibold tracking-wider uppercase">
							Kubernetes
						</div>
						{#if k3sChanges}
							<div
								class="font-mono text-text-secondary mt-1.5 flex flex-wrap items-center gap-1.5 text-md"
							>
								<span class="text-text-faint">{currentK3s}</span>
								<span class="inline-flex items-center gap-1.5 whitespace-nowrap">
									<ArrowRight size={12} class="text-text-ghost" />
									<span class="text-text-primary">{release.k3s}</span>
								</span>
							</div>
							<div class="text-text-muted mt-1 text-sm">each node drains and rejoins</div>
						{:else}
							<div class="font-mono text-text-secondary mt-1.5 text-md">
								{currentK3s ?? release.k3s ?? 'not reported'}
							</div>
							<div class="text-text-muted mt-1 text-sm">
								{release.k3s ? 'unchanged by this release' : 'pin not published'}
							</div>
						{/if}
					</div>
					<div class="rounded-[11px] bg-white/3 px-3.5 py-3">
						<div class="text-text-faint text-xs font-semibold tracking-wider uppercase">Nodes</div>
						<div class="font-mono text-text-primary mt-1.5 text-md">
							{status.nodes.length}
						</div>
						<div class="text-text-muted mt-1 text-sm">
							{servers} controller{servers === 1 ? '' : 's'} first, then {workers} worker{workers ===
							1
								? ''
								: 's'}
						</div>
					</div>
				</div>
			</div>
		{/if}

		{#if running || kind === 'failed'}
			<div class="border-border-subtle mt-5 border-t pt-5">
				<!-- Stage strip: where in the three stages the update is. -->
				<ol aria-label="Update stages" class="grid gap-3 sm:grid-cols-3">
					{#each stages as stage, i (stage.label)}
						{@const done = i < stageIndex}
						{@const active = i === stageIndex}
						{@const failedHere = active && kind === 'failed'}
						<li
							aria-current={active ? 'step' : undefined}
							class="flex min-w-0 items-center gap-2.5 rounded-[11px] border p-3 {failedHere
								? 'border-status-danger/25 bg-status-danger/8'
								: active
									? 'border-accent/30 bg-accent/6'
									: 'border-border-subtle'}"
						>
							<span
								class="mt-px grid size-5.5 flex-none place-items-center rounded-full text-2xs font-semibold {done
									? 'bg-status-success/15 text-status-success'
									: failedHere
										? 'bg-status-danger/15 text-status-danger'
										: active
											? 'bg-accent/15 text-accent-light'
											: 'bg-white/6 text-text-faint'}"
							>
								{#if done}
									<Check size={12} strokeWidth={2.5} />
								{:else if failedHere}
									<TriangleAlert size={11} strokeWidth={2.25} />
								{:else if active}
									<LoaderCircle size={12} class="animate-spin" />
								{:else}
									{i + 1}
								{/if}
							</span>
							<span class="flex min-w-0 flex-col">
								<span
									class="text-md font-medium {active || done
										? 'text-text-primary'
										: 'text-text-faint'}"
								>
									{stage.label}
								</span>
								<span class="text-text-muted text-sm">{stage.sub}</span>
							</span>
						</li>
					{/each}
				</ol>
				<div class="mt-4">
					<div
						role="progressbar"
						aria-label={tracker.phase}
						aria-valuemin={0}
						aria-valuemax={100}
						aria-valuenow={progress.percent}
					>
						<ProgressBar
							pct={progress.percent}
							size="md"
							active={running && !disconnected}
							class={kind === 'failed' ? 'bg-status-danger' : 'bg-accent'}
						/>
					</div>
					<div
						class="text-text-muted mt-2 flex flex-wrap justify-between gap-2 text-md"
						aria-live="polite"
					>
						<span
							>{kind === 'failed'
								? 'Stopped · '
								: disconnected
									? 'Last known · '
									: ''}{tracker.phase}</span
						>
						<span>{progress.done} of {progress.total} steps · {progress.percent}%</span>
					</div>
				</div>
				{#if kind === 'failed'}
					<div
						class="border-status-danger/25 bg-status-danger/8 mt-4 flex items-start gap-3 rounded-[11px] border px-3.5 py-3"
					>
						<TriangleAlert size={16} class="text-status-danger mt-0.5 flex-none" />
						<div class="min-w-0 text-md">
							<p class="text-text-primary font-medium">
								{#if failedStep}
									<span class="font-mono">{failedStep.node}</span> did not finish upgrading
								{:else}
									{stageIndex === 2
										? 'Verification failed'
										: stageIndex === 1
											? 'The platform update failed'
											: 'The node update failed'}
								{/if}
							</p>
							<p class="text-text-muted mt-1 break-words">
								{tracker.activity}
							</p>
							<button
								class="text-accent-nav mt-2 cursor-pointer underline underline-offset-4"
								onclick={() => openDetails(failedStep?.node_id)}
							>
								{failedStep ? 'View the node' : 'View update details'}
							</button>
						</div>
					</div>
				{:else}
					<div class="mt-4 flex flex-wrap items-center justify-between gap-3 text-md">
						<p class="text-text-secondary min-w-0 break-words" role="status">{tracker.activity}</p>
						{#if tracker.active}
							<button
								class="text-accent-nav cursor-pointer hover:underline"
								onclick={() => openDetails(tracker.active?.node_id)}>View node</button
							>
						{/if}
					</div>
					{#if tracker.active && tracker.next}
						<p class="text-text-muted mt-1 text-sm">
							Next node · <span class="font-mono">{tracker.next.node}</span>
						</p>
					{/if}
					{#if operation}
						<p class="mt-1 text-sm text-text-muted">
							Last change {relativeTime(operation.updated_at)}
						</p>
					{/if}
				{/if}
			</div>
		{/if}
	</Card>

	<Card class="p-5">
		<h2 class="text-text-primary text-xl font-semibold">Automatic updates</h2>
		<p class="text-text-muted mt-1 text-md">
			skalid checks the release feed once a day{status.last_checked_at
				? `, last ${relativeTime(status.last_checked_at)}`
				: ''}.
		</p>
		<div class="mt-4 flex flex-col">
			<div class="border-border-subtle border-b py-3.5">
				<Toggle
					checked={status.auto_update}
					label="Install updates automatically"
					description="Install releases after the daily check. Updates that pause registry writes wait for your approval."
					disabled={busy != null}
					onchange={(checked) => saveSettings(status.channel, checked)}
				/>
			</div>
			<div class="flex flex-wrap items-center gap-x-4 gap-y-2.5 py-3.5">
				<div class="flex min-w-0 flex-1 flex-col">
					<span class="text-text-secondary text-base font-medium">Channel</span>
					<span class="text-text-muted text-md leading-relaxed">
						{status.channel === 'beta'
							? 'Beta includes alpha, beta, and release candidates.'
							: 'Stable includes stable releases only. Choose beta for alpha releases.'}
					</span>
				</div>
				<div
					class="border-border-strong inline-flex flex-none rounded-[10px] border p-0.5"
					role="radiogroup"
					aria-label="Release channel"
				>
					{#each ['stable', 'beta'] as const as channel (channel)}
						<button
							type="button"
							role="radio"
							disabled={busy != null}
							aria-checked={status.channel === channel}
							onclick={() =>
								channel !== status.channel && saveSettings(channel, status.auto_update)}
							class="cursor-pointer rounded-[8px] px-3 py-1.25 text-md font-medium transition-colors disabled:cursor-default {status.channel ===
							channel
								? 'bg-accent/15 text-accent-nav'
								: 'text-text-tertiary hover:bg-white/4 hover:text-text-primary'}"
						>
							{channel}
						</button>
					{/each}
				</div>
			</div>
		</div>
	</Card>

	<Card class="p-5">
		<div class="flex items-center gap-2.5">
			<h2 class="text-text-primary text-xl font-semibold">Cluster</h2>
			<span class="text-text-muted text-md">
				{status.nodes.length} node{status.nodes.length === 1 ? '' : 's'}
			</span>
			<Button size="sm" variant="ghost" class="ml-auto" onclick={() => openDetails()}>
				Node details
			</Button>
		</div>
		<div class="mt-3">
			<KeyValueRow
				k="Platform"
				v={status.installed.version}
				href={status.installed.url}
				labelWidth="w-34"
			/>
			<KeyValueRow k="Host agents" v={agentVersions} labelWidth="w-34" />
			<KeyValueRow k="Coordinators" v={coordinatorVersions} labelWidth="w-34" />
			<KeyValueRow k="Kubernetes" v={k3sVersions} labelWidth="w-34" />
			<KeyValueRow
				k="Last update"
				v={status.last_successful
					? `${status.last_successful.target_version} · ${relativeTime(
							status.last_successful.completed_at ?? status.last_successful.updated_at
						)}`
					: 'none recorded'}
				labelWidth="w-34"
			/>
		</div>
		{#if status.installed.url}
			<p class="text-text-muted mt-3 text-sm">
				Every Skali CLI that talks to this cluster fetches release
				<span class="font-mono">{status.installed.version}</span>
				on first contact. To install it by hand, run
				<span class="font-mono">skali upgrade --version {status.installed.version}</span>
				or download it from the release page.
			</p>
		{/if}
	</Card>
</div>
