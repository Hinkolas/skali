// Shapes mirror the skali API (api/openapi.yaml), snake_case included.

export type SourceMode = 'managed' | 'file';

/** Desired presence: active runs, down is stopped, releasing is being deleted. */
export type EnvironmentState = 'active' | 'down' | 'releasing';

/** How the Studio names each state: a stopped environment comes back on the next deploy, a releasing one is being deleted. */
export const ENVIRONMENT_STATE_LABEL: Record<EnvironmentState, string> = {
	active: 'active',
	down: 'stopped',
	releasing: 'deleting'
};

export type ServiceHealth = 'unknown' | 'progressing' | 'healthy' | 'degraded' | 'unhealthy';

/**
 * One step of the access ladder; each includes everything below it. `none`
 * locks an environment (listed by name, contents refused).
 */
export type AccessRole = 'none' | 'read' | 'deploy' | 'maintain' | 'admin';

/** The caller's standing on a project: membership role and effective role per environment name. */
export interface ProjectAccess {
	role: AccessRole;
	/** A membership row backs the role; false only for an instance admin, who sees every project without one. */
	member: boolean;
	environments: Record<string, AccessRole>;
}

/** An environment's automatic backup schedule: five-field cron in UTC and how long its snapshots are kept. */
export interface BackupSchedule {
	schedule: string;
	retention_seconds: number;
	/** complete is the only strategy today; absent reads as complete. */
	strategy?: 'complete';
}

export interface EnvironmentSettings {
	max_role: AccessRole;
	deploy_policy: 'direct' | 'promote-only';
	promote_from: string[];
	priority: 'normal' | 'high';
	/** null when automatic backups are off; manual snapshots always work. */
	backup: BackupSchedule | null;
	/**
	 * How direct deploys are held to the commit the environment runs;
	 * absent from servers that predate it.
	 */
	lineage?: LineageMode;
}

export type LineageMode = 'enforce' | 'warn' | 'off';

/** One user's role on a project (membership) or an environment (cell). */
export interface Member {
	user_id: string;
	email: string;
	name: string;
	role: AccessRole;
	/** Instance admins are admin everywhere; the membership is informational. */
	instance_admin?: boolean;
	/**
	 * Members listing only: effective role per environment name with the
	 * explicit cell (null when inherited). Environments the caller cannot
	 * read are absent.
	 */
	environments?: Record<string, MemberEnvironmentAccess>;
}

export interface MemberEnvironmentAccess {
	role: AccessRole;
	cell: AccessRole | null;
}

export interface Project {
	id: string;
	name: string;
	display_name: string;
	source_mode: SourceMode;
	created_at: string;
	/** When the project's own settings last changed; deploys never move it. */
	updated_at: string;
	/** Set once a delete was decided: the environments are being deleted and the project goes with the last of them. */
	deleting_at?: string;
	access: ProjectAccess;
	/** Present only when the list was fetched with ?include=summary. */
	summary?: ProjectSummary;
}

export interface ProjectSummary {
	environments: SummaryEnvironment[];
	service_counts: ServiceCounts;
	/** The project's last activity: settings, draft, or a visible
	 * environment's deploy, restart, or take-down, whichever is latest. */
	updated_at: string;
}

export interface SummaryEnvironment {
	id: string;
	name: string;
	access: AccessRole;
	/** The configured priority; absent on a locked environment. */
	priority?: EnvironmentSettings['priority'];
	/** Absent on a locked environment. */
	state?: EnvironmentState;
	/** The kernel's cached verdict from its last reconcile pass. */
	health?: ServiceHealth;
	/** When the kernel last evaluated health; absent until the first pass. */
	health_evaluated_at?: string;
	/** The pointer row's revisions; absent where the pointer is unset. */
	target_revision?: { id: string; checksum: string };
	active_revision?: { id: string; checksum: string };
}

export interface ServiceCounts {
	applications: number;
	databases: number;
	buckets: number;
}

export interface Environment {
	id: string;
	project_id: string;
	name: string;
	previous_names?: string[];
	/** The caller's effective role; `none` marks a locked environment, which carries nothing else. */
	access: AccessRole;
	created_at?: string;
	settings?: EnvironmentSettings;
	/** Name of the environment this one was last promoted to (project listing only). */
	last_promotion_target?: string;
	/** Project listing with ?include=summary, unlocked only: the pointer state. */
	state?: EnvironmentState;
	/** Project listing with ?include=summary, unlocked only: the kernel's cached verdict. */
	health?: ServiceHealth;
	/** When the kernel last evaluated health; absent until the first pass. */
	health_evaluated_at?: string;
}
