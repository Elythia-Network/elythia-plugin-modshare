<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<div class="_gaps_s">
	<div :class="$style.note">
		承認したサーバーから届いた、期限内の記録です。行を開くと、そのアカウントの欄が出て、賛同ややりとりをここから行えます。まだ知らないリモートのアカウントは、開いたときにこのサーバーが相手のサーバーから取ってきます。開いた欄での操作は、絞り込み直すと一覧に反映されます。
	</div>
	<div :class="$style.filters">
		<MkSelect v-model="origin" :items="originItems">
			<template #label>送ってきたサーバー</template>
		</MkSelect>
		<MkInput v-model="account" type="text" placeholder="@user@remote.example" @enter="search">
			<template #label>アカウント</template>
		</MkInput>
		<MkSwitch v-model="unendorsed">まだ賛同していないものだけ (このサーバーの利用者と、このサーバーが記録を持っているアカウントは除く)</MkSwitch>
		<div class="_buttons">
			<MkButton :disabled="loading" @click="search">絞り込む</MkButton>
		</div>
	</div>

	<div v-if="error" :class="$style.error">{{ error }}</div>
	<MkLoading v-if="loading && items.length === 0"/>
	<div v-else-if="items.length === 0" :class="$style.note">ありません。</div>

	<div v-for="it in items" :key="it.origin + '/' + it.id" :class="$style.row" data-testid="modshare-received-row">
		<div :class="$style.rowHead">
			<b>{{ acct(it) }}</b>
			<span :class="$style.badge">{{ categoryLabel(it.category) }}</span>
			<span :class="$style.note">{{ it.origin }} から</span>
			<span :class="$style.note">承認済み {{ it.tally.approved }} 中 {{ it.tally.reporting }}</span>
			<span v-if="it.shared" :class="$style.badge">このサーバーの記録あり</span>
			<span v-else-if="it.endorsed" :class="$style.badge">賛同済み</span>
		</div>
		<div :class="$style.text">{{ it.note }}</div>
		<div :class="$style.note">
			更新 <MkTime :time="it.updatedAt" mode="detail"/> ・ 期限 <MkTime :time="it.expiresAt" mode="detail"/>
		</div>
		<div class="_buttons">
			<MkButton v-if="opened[keyOf(it)] == null" small :disabled="opening[keyOf(it)] === true" @click="open(it)">開く</MkButton>
			<MkButton v-else small @click="close(it)">閉じる</MkButton>
		</div>
		<div v-if="openError[keyOf(it)]" :class="$style.error">{{ openError[keyOf(it)] }}</div>
		<div v-if="opened[keyOf(it)]" :class="$style.panel">
			<UserPanel :ctx="{ user: opened[keyOf(it)]! }"/>
		</div>
	</div>

	<div v-if="next" class="_buttons">
		<MkButton :disabled="loading" @click="more">さらに読む</MkButton>
	</div>
</div>
</template>

<script lang="ts" setup>
import { computed, ref, onMounted } from 'vue';
import { MkButton, MkInput, MkLoading, MkSelect, MkSwitch, MkTime } from '@/plugin-api.js';
import type { SlotUser } from '@/plugin-api.js';
import { api, acct, categoryLabel, coreApi, errorMessage } from './api.js';
import type { ReceivedCursor, ReceivedItem, ReceivedPage } from './api.js';
import UserPanel from './UserPanel.vue';

const props = defineProps<{ origins: string[] }>();

const origin = ref('');
const account = ref('');
const unendorsed = ref(false);
const items = ref<ReceivedItem[]>([]);
const next = ref<ReceivedCursor | null>(null);
const loading = ref(false);
const error = ref('');
// 行ごとに開いたアカウント。鍵は (送ってきたサーバー, 記録の id)。
const opened = ref<Record<string, SlotUser | null>>({});
const openError = ref<Record<string, string>>({});
const opening = ref<Record<string, boolean>>({});

const originItems = computed(() => [
	{ label: 'すべて', value: '' },
	...props.origins.map(h => ({ label: h, value: h })),
]);

function keyOf(it: ReceivedItem): string {
	return `${it.origin}/${it.id}`;
}

// 絞り込みは「絞り込む」を押したときの値で固定する。続きを読むときに、入力を
// 書き換えた後の値が混ざらないようにする。
let applied: Record<string, unknown> = {};
// 読み込みの世代。新しく絞り込んだら、それより前の要求の応答は捨てる (Enter での
// 絞り込みは、読み込み中でも走る)。
let generation = 0;
// 絞り込みの世代。続きを読んでも上がらない。開く途中の行は、これが変わったとき
// (一覧が入れ替わったとき) だけ結果を捨てる。
let searchGeneration = 0;

async function load(until: ReceivedCursor | null) {
	const gen = ++generation;
	loading.value = true;
	error.value = '';
	try {
		const page = await api<ReceivedPage>('admin/received', { ...applied, until });
		if (gen !== generation) return;
		items.value = until == null ? page.items : [...items.value, ...page.items];
		next.value = page.next;
	} catch (err) {
		if (gen !== generation) return;
		error.value = errorMessage(err);
		// 失敗した絞り込みの続きを、前の絞り込みの位置で読まない
		if (until == null) {
			items.value = [];
			next.value = null;
		}
	} finally {
		if (gen === generation) loading.value = false;
	}
}

function search() {
	searchGeneration++;
	applied = { origin: origin.value, account: account.value.trim(), unendorsed: unendorsed.value };
	opened.value = {};
	openError.value = {};
	return load(null);
}

function more() {
	if (loading.value) return;
	return load(next.value);
}

// 行を開いたときにだけ、本体に利用者を聞く。知らないリモートのアカウントは、
// このとき本体が相手のサーバーへ取りに行く。一覧を出しただけでは取りに行かない。
async function open(it: ReceivedItem) {
	const key = keyOf(it);
	// 開く途中で絞り込み直したら、結果を書き戻さない (続きを読んだだけなら書き戻す)
	const gen = searchGeneration;
	opening.value = { ...opening.value, [key]: true };
	openError.value = { ...openError.value, [key]: '' };
	try {
		const u = await coreApi<{ id: string; username: string; host: string | null }>('users/show', { username: it.username, host: it.host });
		if (gen !== searchGeneration) return;
		opened.value = { ...opened.value, [key]: { id: u.id, username: u.username, host: u.host } };
	} catch (err) {
		if (gen !== searchGeneration) return;
		openError.value = { ...openError.value, [key]: `アカウントを開けませんでした: ${errorMessage(err)}` };
	} finally {
		const rest = { ...opening.value };
		delete rest[key];
		opening.value = rest;
	}
}

function close(it: ReceivedItem) {
	const rest = { ...opened.value };
	delete rest[keyOf(it)];
	opened.value = rest;
}

onMounted(search);
</script>

<style lang="scss" module>
.filters {
	display: flex;
	flex-direction: column;
	gap: 8px;
}

.row {
	display: flex;
	flex-direction: column;
	gap: 6px;
	padding: 8px 0;
	border-top: solid 1px var(--MI_THEME-divider);
}

.rowHead {
	display: flex;
	align-items: baseline;
	flex-wrap: wrap;
	gap: 4px 8px;
	overflow-wrap: anywhere;
}

.badge {
	padding: 2px 8px;
	border-radius: 999px;
	background: var(--MI_THEME-buttonBg);
	font-size: 0.85em;
}

.panel {
	padding: 8px 12px;
	border-radius: 8px;
	background: var(--MI_THEME-bg);
}

.text {
	white-space: pre-wrap;
	overflow-wrap: anywhere;
}

.note {
	font-size: 0.85em;
	opacity: 0.8;
	overflow-wrap: anywhere;
}

.error {
	color: var(--MI_THEME-error);
	font-size: 0.85em;
}
</style>
