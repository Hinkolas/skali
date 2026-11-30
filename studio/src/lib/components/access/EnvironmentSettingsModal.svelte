<script module lang="ts">
	import type { ModalOptions } from '#lib/stores/modal.svelte.ts';

	export const modalOptions = {
		label: 'Environment settings',
		size: 'lg'
	} satisfies ModalOptions;
</script>

<script lang="ts">
	// Modal editor for one environment's access ceiling, deploy policy,
	// promotion sources, lineage check, priority, and automatic backup
	// schedule. Each control is shaped like the setting it edits: the ceiling
	// is a rung on the role ladder, the lineage check a three-way segment,
	// policy, priority and backups are switches with contextual copy,
	// sources are toggle chips, the schedule is a cron field with a retention
	// picker. A schedule on a project that declares nothing to snapshot is
	// allowed but flagged as idle (#55). Saves a diff with PATCH and closes;
	// the sudo reauth prompt layers above this modal on the stack.
	import { slide } from 'svelte/transition';
	import { cubicOut } from 'svelte/easing';
	import { goto, refreshAll } from '$app/navigation';
	import { page } from '$app/state';
	import Plus from '@lucide/svelte/icons/plus';
	import X from '@lucide/svelte/icons/x';
	import TriangleAlert from '@lucide/svelte/icons/triangle-alert';
	import { api, ApiError } from '#lib/api/client.ts';
	import { ROLES, ROLE_RANK, ROLE_HINT, requiredTitle } from '#lib/access.ts';
	import { SCHEDULE_IDLE_DETAIL } from '#lib/backups.ts';
	import { describeCron, describeSeconds, isValidCron, nextCronFire } from '#lib/cron.ts';
	import { formatDateTime } from '#lib/format.ts';
	import { hasStatefulServices } from '#lib/models/service.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';
	import Button from '#lib/components/ui/Button.svelte';
	import Menu from '#lib/components/ui/Menu.svelte';
	import MenuItem from '#lib/components/ui/MenuItem.svelte';
	import ModalHeader from '#lib/components/ui/ModalHeader.svelte';
	import Select from '#lib/components/ui/Select.svelte';
	import Switch from '#lib/components/ui/Switch.svelte';
	import TextInput from '#lib/components/ui/TextInput.svelte';
	import type { ProjectDefinition } from '#lib/types/definition.ts';
	import type {
		AccessRole,
		BackupSchedule,
		Environment,
		EnvironmentSettings,
		LineageMode
	} from '#lib/types/project.ts';

	let {
		environment,
		environments,
		definition,
		canEdit,
		instanceAdmin,
		close
	}: {
		environment: Environment;
		/** All environments of the project, for the promotion sources. */
		environments: Environment[];
		/**
		 * The project's draft definition, standing in for the active revision
		 * the way the manual backup guard reads it: it decides whether a
		 * schedule has anything to snapshot. null when the project has none.
		 */
		definition: ProjectDefinition | null;
		canEdit: boolean;
		instanceAdmin: boolean;
		close: (saved?: boolean) => void;
	} = $props();

	// svelte-ignore state_referenced_locally
	const settings = environment.settings as EnvironmentSettings;
	// svelte-ignore state_referenced_locally
	const others = environments.filter((e) => e.id !== environment.id);
	// svelte-ignore state_referenced_locally
	const readOnlyTitle = requiredTitle('admin', 'environment', environment.name);

	// Seeded once from the open-time snapshot: the modal closes on save, so it
	// never has to track a reload underneath it.
	let maxRole = $state(settings.max_role);
	let deployPolicy = $state(settings.deploy_policy);
	let promoteFrom = $state<string[]>([...settings.promote_from]);
	let priority = $state(settings.priority);
	// Older servers report no lineage; the control then stays hidden.
	const savedLineage = settings.lineage;
	let lineage = $state<LineageMode>(settings.lineage ?? 'enforce');
	// The schedule fields keep their last values while the switch is off, so
	// toggling it back on restores them instead of the defaults.
	let backupOn = $state(settings.backup !== null);
	let schedule = $state(settings.backup?.schedule ?? '0 3 * * *');
	let retention = $state(settings.backup?.retention_seconds ?? 604800);
	let saving = $state(false);
	// svelte-ignore state_referenced_locally
	let newName = $state(environment.name);
	const nameValid = $derived(/^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(newName));
	const nameTaken = $derived(
		environments.some(
			(e) => e.id !== environment.id && (e.name === newName || e.previous_names?.includes(newName))
		)
	);
	async function rename() {
		if (!canEdit || saving || dirty || !nameValid || nameTaken || newName === environment.name)
			return;
		saving = true;
		try {
			await api.patch(`/v1/environments/${environment.id}`, { name: newName });
			toast.success(`Renamed ${environment.name} to ${newName}`);
			const url = new URL(page.url.href);
			if (
				url.searchParams.get('env') === environment.name ||
				environment.previous_names?.includes(url.searchParams.get('env') ?? '')
			) {
				url.searchParams.set('env', newName);
				await goto(url, { replace: true, refreshAll: true });
			} else {
				await refreshAll();
			}
			close(true);
		} catch (err) {
			toast.error(err instanceof ApiError ? err.message : 'Could not rename the environment');
		} finally {
			saving = false;
		}
	}

	// Retention is a coarse policy knob: presets cover the sensible windows
	// and a value set elsewhere (the CLI takes any duration) stays selectable.
	const RETENTIONS: [number, string][] = [
		[86400, '1 day'],
		[259200, '3 days'],
		[604800, '7 days'],
		[1209600, '2 weeks'],
		[2419200, '4 weeks'],
		[7776000, '90 days']
	];
	const retentionOptions = $derived.by((): [number, string][] => {
		const current = settings.backup?.retention_seconds;
		if (current === undefined || RETENTIONS.some(([s]) => s === current)) return RETENTIONS;
		const extra: [number, string] = [current, describeSeconds(current)];
		return [...RETENTIONS, extra].toSorted((a, b) => a[0] - b[0]);
	});

	const isProtected = $derived(deployPolicy === 'promote-only');
	// Tokens render straight from the value, so a stale name (a deleted
	// environment) stays visible and removable; the picker offers the rest.
	const remaining = $derived(others.filter((o) => !promoteFrom.includes(o.name)));

	// One contextual sentence per control instead of a static paragraph each.
	const ceilingHint = $derived(
		maxRole === 'admin'
			? 'No ceiling: project roles apply here in full.'
			: maxRole === 'none'
				? 'Locked for inherited roles: without an explicit grant, members see this environment by name only.'
				: `Project roles are capped at ${maxRole} here; explicit grants and project admins are never capped.`
	);
	const policyHint = $derived(
		isProtected
			? 'Direct deploys are refused: revisions arrive by promotion, rollback, or a recorded admin bypass.'
			: 'Deploys land here directly; promotions and rollbacks work too.'
	);
	const LINEAGE_MODES: LineageMode[] = ['enforce', 'warn', 'off'];
	const lineageHint = $derived(
		lineage === 'enforce'
			? 'A deploy from a checkout without the running commit is refused; admins may bypass it on the record.'
			: lineage === 'warn'
				? 'A deploy from a checkout without the running commit goes ahead with a warning.'
				: 'Deploys are not compared with the running commit; commits are still recorded.'
	);
	const priorityHint = $derived(
		priority === 'high'
			? 'Keeps running when resources are tight; inheriting members start read-only.'
			: 'Yields to high priority environments when resources are tight.'
	);

	// Gate on the saved value, not the live one, so lowering high to normal
	// stays reversible until the save actually happens.
	const priorityEditable = $derived(canEdit && (instanceAdmin || settings.priority === 'high'));
	const priorityTitle = $derived(
		!canEdit
			? readOnlyTitle
			: priorityEditable
				? undefined
				: 'instance admin required to raise an environment to high priority'
	);

	const cronOk = $derived(isValidCron(schedule));
	const nextFire = $derived(cronOk ? nextCronFire(schedule) : null);
	const backupHint = $derived(
		!backupOn
			? 'Off: only manual snapshots, kept until deleted.'
			: cronOk
				? `${describeCron(schedule)} UTC` +
					(nextFire ? ` · next ${formatDateTime(nextFire.toISOString())} local` : '')
				: 'Not a five-field cron expression (minute hour day-of-month month day-of-week).'
	);
	const backupValue = $derived<BackupSchedule | null>(
		backupOn ? { schedule: schedule.trim(), retention_seconds: retention } : null
	);
	// On, but with nothing to snapshot: the server accepts the schedule and
	// skips its fires until a deploy declares a database, bucket, or volume.
	// The manual "Back up now" button is refused for the same reason; here
	// the switch stays usable so the schedule is in place when that happens.
	const backupIdle = $derived(backupOn && !hasStatefulServices(definition));
	function sameBackup(a: BackupSchedule | null, b: BackupSchedule | null): boolean {
		if (a === null || b === null) return a === b;
		return a.schedule === b.schedule && a.retention_seconds === b.retention_seconds;
	}

	const dirty = $derived(
		maxRole !== settings.max_role ||
			deployPolicy !== settings.deploy_policy ||
			priority !== settings.priority ||
			(savedLineage !== undefined && lineage !== savedLineage) ||
			promoteFrom.join(',') !== settings.promote_from.join(',') ||
			!sameBackup(backupValue, settings.backup)
	);
	const canSave = $derived(dirty && (!backupOn || cronOk));

	function rungClass(role: AccessRole): string {
		const selected = role === maxRole;
		const within = ROLE_RANK[role] <= ROLE_RANK[maxRole];
		if (selected) return 'inset-ring inset-ring-accent/25 bg-accent/15 text-accent-nav';
		if (within) return `bg-accent/6 text-text-secondary ${canEdit ? 'hover:bg-accent/10' : ''}`;
		return `text-text-ghost ${canEdit ? 'hover:bg-white/4 hover:text-text-tertiary' : ''}`;
	}

	function togglePromoteFrom(name: string) {
		promoteFrom = promoteFrom.includes(name)
			? promoteFrom.filter((n) => n !== name)
			: [...promoteFrom, name];
	}

	async function save() {
		if (!canSave || saving) return;
		const patch: Partial<{
			max_role: AccessRole;
			deploy_policy: string;
			promote_from: string[];
			priority: string;
			lineage: LineageMode;
			backup: BackupSchedule | null;
		}> = {};
		if (maxRole !== settings.max_role) patch.max_role = maxRole;
		if (deployPolicy !== settings.deploy_policy) patch.deploy_policy = deployPolicy;
		if (promoteFrom.join(',') !== settings.promote_from.join(',')) patch.promote_from = promoteFrom;
		if (priority !== settings.priority) patch.priority = priority;
		if (savedLineage !== undefined && lineage !== savedLineage) patch.lineage = lineage;
		if (!sameBackup(backupValue, settings.backup)) patch.backup = backupValue;
		saving = true;
		try {
			await api.patch(`/v1/environments/${environment.id}`, patch);
			const description = patch.priority
				? 'Application pods roll onto the new priority class.'
				: 'backup' in patch
					? patch.backup
						? backupIdle
							? 'The schedule is saved; snapshots start once a deploy declares a database, bucket, or volume.'
							: 'Automatic backups start at the next scheduled time.'
						: 'Automatic backups are off; existing snapshots stay and no longer expire.'
					: undefined;
			toast.success(`Updated ${environment.name}`, description ? { description } : undefined);
			await refreshAll();
			close(true);
		} catch (err) {
			toast.error(err instanceof ApiError ? err.message : 'Could not update the environment');
		} finally {
			saving = false;
		}
	}
</script>

<ModalHeader title={environment.name} mono>
	Environment settings{#if !canEdit}
		· {readOnlyTitle} to change these.{/if}
</ModalHeader>

<div class="divide-border-subtle flex flex-col divide-y overflow-y-auto">
	<form
		class="flex flex-col gap-2.5 px-5.5 py-4"
		onsubmit={(event) => {
			event.preventDefault();
			void rename();
		}}
	>
		<div class="flex items-end gap-2">
			<label class="text-text-primary min-w-0 flex-1 text-base font-medium">
				Environment name
				<div class="mt-2">
					<TextInput
						bind:value={newName}
						mono
						disabled={!canEdit || saving}
						invalid={!nameValid || nameTaken}
					/>
				</div>
			</label>
			<Button
				type="submit"
				disabled={!canEdit ||
					saving ||
					dirty ||
					!nameValid ||
					nameTaken ||
					newName === environment.name}>Rename</Button
			>
		</div>
		<p class="text-text-muted text-md leading-relaxed">
			{#if nameTaken}This name belongs to another environment, including its previous names.
			{:else if !nameValid}Use up to 63 lowercase letters, numbers and hyphens, starting with a
				letter and ending with a letter or number.
			{:else if dirty}Save or discard your other settings changes before renaming.
			{:else}Data and backups stay in place. Existing checkout bindings keep working.{/if}
		</p>
	</form>
	<!-- Ceiling: the ladder itself is the control; rungs at or below the
	     ceiling read as reachable, rungs above sit outside it. -->
	<div class="flex flex-col gap-2.5 px-5.5 py-4">
		<span class="text-text-primary text-base font-medium">Ceiling for inherited roles</span>
		<div
			role="radiogroup"
			aria-label="Ceiling of {environment.name}"
			class="border-border-strong grid grid-cols-5 overflow-hidden rounded-lg border"
		>
			{#each ROLES as role, i (role)}
				<button
					type="button"
					role="radio"
					aria-checked={role === maxRole}
					disabled={!canEdit}
					title={canEdit ? ROLE_HINT[role] : readOnlyTitle}
					onclick={() => (maxRole = role)}
					class="py-1.75 font-mono text-sm transition-colors focus-visible:z-10 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent/70 {i >
					0
						? 'border-border-subtle border-l'
						: ''} {rungClass(role)} {canEdit ? 'cursor-pointer' : 'cursor-default'}"
				>
					{role}
				</button>
			{/each}
		</div>
		<span class="text-text-muted text-md leading-relaxed">{ceilingHint}</span>
	</div>

	<!-- Deploy policy: protection is on or off; the sources only exist while
	     it is on, so they live inside the switched-on state. -->
	<div class="flex flex-col px-5.5 py-4">
		<button
			type="button"
			role="switch"
			aria-checked={isProtected}
			disabled={!canEdit}
			title={canEdit ? undefined : readOnlyTitle}
			onclick={() => (deployPolicy = isProtected ? 'direct' : 'promote-only')}
			class="flex w-full items-center justify-between gap-4 rounded-lg text-left focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-accent/70 {canEdit
				? 'cursor-pointer'
				: 'cursor-default'}"
		>
			<span class="flex flex-col gap-0.5">
				<span class="text-text-primary text-base font-medium">Deploy policy</span>
				<span class="text-text-muted text-md leading-relaxed">{policyHint}</span>
			</span>
			<span class="flex flex-none items-center gap-2.5">
				<span class="font-mono text-md {isProtected ? 'text-accent-light' : 'text-text-faint'}">
					{deployPolicy}
				</span>
				<Switch checked={isProtected} />
			</span>
		</button>
		{#if isProtected}
			<div transition:slide={{ duration: 180, easing: cubicOut }}>
				<div class="border-border-subtle mt-3.5 ml-1 flex flex-col gap-2 border-l pl-4">
					<span class="text-text-tertiary text-md font-medium">Accepts promotions from</span>
					<div class="flex flex-wrap items-center gap-1.5">
						{#each promoteFrom as name (name)}
							<span
								class="border-accent/50 bg-accent/10 text-accent-nav font-mono inline-flex items-center gap-1 rounded-full border py-1 pr-1.5 pl-2.5 text-md"
							>
								{name}
								{#if canEdit}
									<button
										type="button"
										aria-label="Remove {name} from the promotion sources"
										onclick={() => togglePromoteFrom(name)}
										class="text-accent-nav/60 hover:text-accent-nav cursor-pointer rounded-full p-0.5 transition-colors focus-visible:outline-2 focus-visible:outline-accent/70"
									>
										<X size={12} strokeWidth={2.5} />
									</button>
								{/if}
							</span>
						{:else}
							<span
								title="Until a source is added, any environment of the project may promote here."
								class="border-border-strong text-text-faint font-mono inline-flex items-center rounded-full border border-dashed px-2.5 py-1 text-md"
							>
								any environment
							</span>
						{/each}
						{#if canEdit && remaining.length}
							<Menu
								label="Add a promotion source"
								triggerClass="text-text-tertiary hover:bg-white/4 hover:text-text-primary inline-flex cursor-pointer items-center gap-1 rounded-full border border-transparent px-2 py-1 text-md transition-colors focus-visible:outline-2 focus-visible:outline-accent/70"
							>
								{#snippet trigger()}
									<Plus size={13} strokeWidth={2} class="flex-none" />
									{promoteFrom.length ? 'Add' : 'Restrict to'}
								{/snippet}
								{#each remaining as other (other.id)}
									<MenuItem onselect={() => togglePromoteFrom(other.name)}>
										<span class="font-mono text-md">{other.name}</span>
									</MenuItem>
								{/each}
							</Menu>
						{:else if !others.length}
							<span class="text-text-muted text-md">No other environments yet.</span>
						{/if}
					</div>
				</div>
			</div>
		{/if}
	</div>

	<!-- Lineage: how a direct deploy is held to the commit the environment
	     runs. Three modes, so a segment rather than a switch. -->
	{#if savedLineage !== undefined}
		<div class="flex flex-col gap-2.5 px-5.5 py-4">
			<span class="text-text-primary text-base font-medium">Commit lineage check</span>
			<div
				role="radiogroup"
				aria-label="Commit lineage check of {environment.name}"
				class="border-border-strong grid grid-cols-3 overflow-hidden rounded-lg border"
			>
				{#each LINEAGE_MODES as mode, i (mode)}
					<button
						type="button"
						role="radio"
						aria-checked={mode === lineage}
						disabled={!canEdit}
						title={canEdit ? undefined : readOnlyTitle}
						onclick={() => (lineage = mode)}
						class="py-1.75 font-mono text-sm transition-colors focus-visible:z-10 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent/70 {i >
						0
							? 'border-border-subtle border-l'
							: ''} {mode === lineage
							? 'inset-ring inset-ring-accent/25 bg-accent/15 text-accent-nav'
							: `text-text-tertiary ${canEdit ? 'hover:bg-white/4 hover:text-text-secondary' : ''}`} {canEdit
							? 'cursor-pointer'
							: 'cursor-default'}"
					>
						{mode}
					</button>
				{/each}
			</div>
			<span class="text-text-muted text-md leading-relaxed">{lineageHint}</span>
		</div>
	{/if}

	<!-- Priority: high or normal, with the pod-roll consequence surfaced only
	     once the value actually changed. -->
	<div class="flex flex-col px-5.5 py-4">
		<button
			type="button"
			role="switch"
			aria-checked={priority === 'high'}
			disabled={!priorityEditable}
			title={priorityTitle}
			onclick={() => (priority = priority === 'high' ? 'normal' : 'high')}
			class="flex w-full items-center justify-between gap-4 rounded-lg text-left focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-accent/70 {priorityEditable
				? 'cursor-pointer'
				: 'cursor-default'}"
		>
			<span class="flex flex-col gap-0.5">
				<span class="text-text-primary text-base font-medium">Priority</span>
				<span class="text-text-muted text-md leading-relaxed">{priorityHint}</span>
			</span>
			<span class="flex flex-none items-center gap-2.5">
				<span
					class="font-mono text-md {priority === 'high' ? 'text-accent-light' : 'text-text-faint'}"
				>
					{priority}
				</span>
				<Switch checked={priority === 'high'} />
			</span>
		</button>
		{#if priority !== settings.priority}
			<div transition:slide={{ duration: 180, easing: cubicOut }}>
				<div class="text-status-warning mt-2.5 flex items-center gap-1.5">
					<TriangleAlert size={13} class="flex-none" />
					<span class="text-md">
						Saving rolls the environment's application pods onto the new priority class.
					</span>
				</div>
			</div>
		{/if}
	</div>

	<!-- Automatic backups: on or off; the schedule and retention only exist
	     while it is on, so they live inside the switched-on state. -->
	<div class="flex flex-col px-5.5 py-4">
		<button
			type="button"
			role="switch"
			aria-checked={backupOn}
			disabled={!canEdit}
			title={canEdit ? undefined : readOnlyTitle}
			onclick={() => (backupOn = !backupOn)}
			class="flex w-full items-center justify-between gap-4 rounded-lg text-left focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-accent/70 {canEdit
				? 'cursor-pointer'
				: 'cursor-default'}"
		>
			<span class="flex flex-col gap-0.5">
				<span class="text-text-primary text-base font-medium">Automatic backups</span>
				<span class="text-text-muted text-md leading-relaxed">{backupHint}</span>
			</span>
			<span class="flex flex-none items-center gap-2.5">
				<span class="font-mono text-md {backupOn ? 'text-accent-light' : 'text-text-faint'}">
					{backupOn ? 'on' : 'off'}
				</span>
				<Switch checked={backupOn} />
			</span>
		</button>
		{#if backupOn}
			<div transition:slide={{ duration: 180, easing: cubicOut }}>
				<div class="border-border-subtle mt-3.5 ml-1 flex flex-col gap-3 border-l pl-4">
					{#if backupIdle}
						<div class="text-status-warning flex items-start gap-1.5">
							<TriangleAlert size={13} class="mt-0.75 flex-none" />
							<span class="text-md leading-relaxed">
								Nothing to back up yet: no database, bucket, or volume is declared. {SCHEDULE_IDLE_DETAIL}
							</span>
						</div>
					{/if}
					<label class="flex flex-col gap-1.5">
						<span class="text-text-tertiary text-md font-medium">Schedule (cron, UTC)</span>
						<TextInput
							bind:value={schedule}
							mono
							invalid={!cronOk}
							disabled={!canEdit}
							placeholder="0 3 * * *"
							autocomplete="off"
						/>
					</label>
					<label class="flex flex-col gap-1.5">
						<span class="text-text-tertiary text-md font-medium">Keep snapshots for</span>
						<Select bind:value={retention} disabled={!canEdit}>
							{#each retentionOptions as [seconds, label] (seconds)}
								<option value={seconds}>{label}</option>
							{/each}
						</Select>
						<span class="text-text-muted text-sm leading-relaxed">
							Snapshots the schedule takes are deleted after this; the newest one is always kept.
							Manual snapshots never expire.
						</span>
					</label>
				</div>
			</div>
		{/if}
	</div>
</div>

<div class="border-border-subtle bg-surface-raised/50 flex justify-end gap-2 border-t px-5.5 py-3">
	{#if canEdit}
		<Button variant="ghost" onclick={() => close(false)}>Cancel</Button>
		<Button variant="primary" busy={saving} disabled={!canSave} onclick={save}>Save</Button>
	{:else}
		<Button variant="secondary" onclick={() => close(false)}>Close</Button>
	{/if}
</div>
