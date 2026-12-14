<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<!--
	権限が無いときと読み込みに失敗したときは何も出さない。ローカルの利用者は
	共有の対象外なので、届いた記録があるときだけ出す (そのアカウントについて
	何が言われているかを、このサーバーの運営者が知れるように)。
-->
<div v-if="view && (view.remote || view.received.length > 0)" :class="$style.root">
	<div :class="$style.head">
		<i class="ti ti-share"></i>
		<span>他のサーバーからのモデレーション情報</span>
		<span :class="$style.meta">承認したサーバーから届いた助言です。自動では何もしません。判断はモデレーターが行ってください。</span>
	</div>

	<div v-if="view.received.length === 0" :class="$style.meta">届いている情報はありません。</div>
	<div v-for="r in view.received" :key="r.origin + r.id" :class="$style.item">
		<div :class="$style.itemHead">
			<b>{{ r.origin }}</b>
			<span :class="$style.badge">{{ categoryLabel(r.category) }}</span>
			<span :class="$style.meta">更新 <MkTime :time="r.updatedAt"/> ・ 期限 <MkTime :time="r.expiresAt" mode="detail"/></span>
		</div>
		<div :class="$style.text">{{ r.note }}</div>
		<div :class="$style.meta">記録の対象: {{ acct(r) }} ({{ r.uri }})</div>
	</div>

	<div v-if="!view.remote" :class="$style.meta">このサーバーの利用者についての記録です。このサーバーの利用者は共有できません。</div>

	<details v-if="view.remote" :class="$style.share" :open="view.shared != null">
		<summary :class="$style.label">このサーバーからの共有</summary>
		<div class="_gaps_s">
			<div :class="$style.warn">
				共有すると、承認したサーバーと、このアカウントのサーバーの運営者に、ここに書いた内容が渡ります(第三者への提供にあたります)。書き手として出るのはサーバー名だけです。
			</div>
			<div v-if="view.shared" :class="$style.meta">
				共有中 (版 {{ view.shared.version }}) ・ 期限 <MkTime :time="view.shared.expiresAt" mode="detail"/>
			</div>
			<MkSelect v-model="category" :items="categoryItems">
				<template #label>種類</template>
			</MkSelect>
			<label :class="$style.label" for="modshare-note">内容</label>
			<textarea id="modshare-note" v-model="note" :class="$style.textarea" rows="4" :maxlength="2000"></textarea>
			<div :class="$style.meta">保存すると期限は {{ view.ttlDays }} 日後になります。期限までに更新しなければ、共有は止まります。</div>
			<div class="_buttons">
				<MkButton primary :disabled="busy || note.trim() === ''" @click="share">{{ view.shared ? '更新して共有' : '共有する' }}</MkButton>
				<MkButton v-if="view.shared && !confirmStop" :disabled="busy" danger @click="confirmStop = true">共有を停止</MkButton>
			</div>
			<div v-if="view.shared && confirmStop" class="_gaps_s">
				<div :class="$style.warn">次の同期で相手のサーバーからも消えますが、相手の手元に残っている可能性があります(既に読まれた内容や、相手が保存したものは取り消せません)。</div>
				<div class="_buttons">
					<MkButton danger :disabled="busy" @click="stop">停止する</MkButton>
					<MkButton :disabled="busy" @click="confirmStop = false">やめる</MkButton>
				</div>
			</div>
			<div v-if="error" :class="$style.error">{{ error }}</div>
		</div>
	</details>
</div>
</template>

<script lang="ts" setup>
import { ref, computed, onMounted } from 'vue';
import { MkButton, MkSelect, MkTime } from '@/plugin-api.js';
import type { SlotContext } from '@/plugin-api.js';
import { api, acct, categoryLabel, errorMessage, CATEGORIES } from './api.js';
import type { Subject, UserView } from './api.js';

const props = defineProps<{ ctx: SlotContext }>();

const user = computed(() => props.ctx.user);
const view = ref<UserView | null>(null);
const category = ref('spam');
const note = ref('');
const busy = ref(false);
const error = ref('');
const confirmStop = ref(false);

const categoryItems = CATEGORIES.map(c => ({ label: c.label, value: c.value }));

function fill(v: UserView) {
	view.value = v;
	category.value = v.shared?.category ?? 'spam';
	note.value = v.shared?.note ?? '';
	confirmStop.value = false;
}

async function load() {
	const u = user.value;
	if (u == null) return;
	try {
		fill(await api<UserView>('user', { userId: u.id }));
	} catch {
		view.value = null;
	}
}

async function run(fn: () => Promise<unknown>) {
	busy.value = true;
	error.value = '';
	try {
		await fn();
		await load();
	} catch (err) {
		error.value = errorMessage(err);
	} finally {
		busy.value = false;
	}
}

function share() {
	const u = user.value;
	if (u == null) return;
	return run(() => api<Subject>('share', { userId: u.id, category: category.value, note: note.value }));
}

function stop() {
	const s = view.value?.shared;
	if (s == null) return;
	return run(() => api('stop', { id: s.id }));
}

onMounted(load);
</script>

<style lang="scss" module>
.root {
	display: flex;
	flex-direction: column;
	gap: 8px;
	padding: 10px 12px;
	border: solid 1px var(--MI_THEME-divider);
	border-radius: 8px;
	font-size: 0.9em;
}

.head {
	display: flex;
	align-items: baseline;
	flex-wrap: wrap;
	gap: 4px 8px;
	font-weight: 700;
}

.item {
	display: flex;
	flex-direction: column;
	gap: 4px;
	padding: 8px 0;
	border-top: solid 1px var(--MI_THEME-divider);
}

.itemHead {
	display: flex;
	align-items: baseline;
	flex-wrap: wrap;
	gap: 4px 8px;
}

.badge {
	padding: 2px 8px;
	border-radius: 999px;
	background: var(--MI_THEME-buttonBg);
}

.share {
	border-top: solid 1px var(--MI_THEME-divider);
	padding-top: 8px;
}

.label {
	opacity: 0.7;
	font-size: 0.9em;
}

.text {
	white-space: pre-wrap;
	overflow-wrap: anywhere;
}

.textarea {
	box-sizing: border-box;
	width: 100%;
	padding: 8px;
	border: solid 1px var(--MI_THEME-inputBorder);
	border-radius: 6px;
	background: var(--MI_THEME-panel);
	color: inherit;
	font: inherit;
	resize: vertical;
}

.meta {
	opacity: 0.6;
	font-size: 0.85em;
	font-weight: normal;
	overflow-wrap: anywhere;
}

.warn {
	color: var(--MI_THEME-warn);
	overflow-wrap: anywhere;
}

.error {
	color: var(--MI_THEME-error);
	overflow-wrap: anywhere;
}
</style>
