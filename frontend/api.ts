/*
 * SPDX-FileCopyrightText: Elythia-Network
 * SPDX-License-Identifier: AGPL-3.0-only
 */

let call: <T>(endpoint: string, params?: Record<string, unknown>) => Promise<T>;

/** Called once from the plugin's setup. */
export function initApi(fn: typeof call): void {
	call = fn;
}

export function api<T>(path: string, params: Record<string, unknown> = {}): Promise<T> {
	return call<T>(`plugin/modshare/${path}`, params);
}

/** Calls an endpoint of Elythia itself (not of this plugin). */
export function coreApi<T>(endpoint: string, params: Record<string, unknown> = {}): Promise<T> {
	return call<T>(endpoint, params);
}

export function errorMessage(err: unknown): string {
	return (err as { message?: string } | null)?.message ?? '失敗しました';
}

export type Subject = {
	id: string;
	version: number;
	uri: string;
	username: string;
	host: string;
	category: string;
	note: string;
	createdAt: string;
	updatedAt: string;
	expiresAt: string;
};

export type Received = Subject & {
	origin: string;
	receivedAt: string;
};

export type Endorsement = {
	id: string;
	host: string;
	username: string;
	createdAt: string;
	updatedAt: string;
	expiresAt: string;
};

export type Reporter = {
	host: string;
	record: boolean;
	endorsed: boolean;
};

export type Tally = {
	approved: number;
	reporting: number;
	reporters: Reporter[];
};

export type Post = {
	id: string;
	recordOrigin: string;
	recordId: string;
	author: string;
	own: boolean;
	body: string;
	createdAt: string;
	expiresAt: string;
};

export type UserView = {
	remote: boolean;
	shared: Subject | null;
	received: Received[];
	ttlDays: number;
	endorsement: Endorsement | null;
	canEndorse: boolean;
	tally: Tally;
	posts: Post[];
	self: string;
};

export type PeerStatus = 'pending' | 'approved' | 'rejected';

export type PeerRow = {
	host: string;
	status: PeerStatus;
	firstSeenAt: string;
	updatedAt: string;
	lastSyncedAt: string | null;
	syncing: boolean;
	received: number;
	endorsements: number;
	posts: number;
};

export type SharedRow = Subject & {
	expiring: boolean;
	expired: boolean;
};

export type EndorsedRow = Endorsement & {
	expiring: boolean;
	expired: boolean;
};

export type Settings = {
	ttlDays: number;
};

export type State = {
	settings: Settings;
	canEdit: boolean;
	peers: PeerRow[];
	shared: SharedRow[];
	endorsed: EndorsedRow[];
	approved: number;
};

export type PeerInfo = {
	hasPlugin: boolean;
	hasPluginUnknown: boolean;
	known: boolean;
	followingCount: number;
	followersCount: number;
	notesCount: number;
	usersCount: number;
};

export const CATEGORIES: { value: string; label: string }[] = [
	{ value: 'spam', label: 'スパム' },
	{ value: 'harassment', label: '嫌がらせ' },
	{ value: 'hate', label: '差別・憎悪' },
	{ value: 'illegal', label: '違法なコンテンツ' },
	{ value: 'impersonation', label: 'なりすまし' },
	{ value: 'other', label: 'その他' },
];

export function categoryLabel(c: string): string {
	return CATEGORIES.find(x => x.value === c)?.label ?? c;
}

const STATUS_LABELS: Record<PeerStatus, string> = {
	pending: '保留',
	approved: '承認済み',
	rejected: '拒否',
};

export function statusLabel(s: PeerStatus): string {
	return STATUS_LABELS[s];
}

export function acct(s: { username: string; host: string }): string {
	return `@${s.username}@${s.host}`;
}

/** Position after which the next page of received records starts. */
export type ReceivedCursor = {
	updatedAt: string;
	origin: string;
	id: string;
};

/** A row of the received records on the admin page (Elythia-Network/elythia#4474). */
export type ReceivedItem = Received & {
	shared: boolean;
	endorsed: boolean;
	tally: Tally;
};

export type ReceivedPage = {
	items: ReceivedItem[];
	next: ReceivedCursor | null;
};
