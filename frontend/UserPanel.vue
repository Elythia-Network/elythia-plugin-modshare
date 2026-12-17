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
<div v-if="view && (view.remote || view.received.length > 0 || view.tally.reporting > 0)" :class="$style.root">
	<div :class="$style.head">
		<i class="ti ti-share"></i>
		<span>他のサーバーからのモデレーション情報</span>
		<span :class="$style.meta">承認したサーバーから届いた助言です。自動では何もしません。判断はモデレーターが行ってください。</span>
	</div>

	<div v-if="view.tally.approved > 0" :class="$style.tally">
		<b>承認済みの {{ view.tally.approved }} サーバー中 {{ view.tally.reporting }} が報告</b>
		<span v-if="view.tally.reporters.length > 0" :class="$style.meta">
			({{ view.tally.reporters.map(reporterLabel).join('、') }})
		</span>
		<span v-if="view.shared && !isPast(view.shared.expiresAt)" :class="$style.meta">このサーバーも共有しています(数には入れていません)。</span>
		<span v-else-if="view.endorsement && !isPast(view.endorsement.expiresAt)" :class="$style.meta">このサーバーも賛同しています(数には入れていません)。</span>
	</div>

	<div v-if="view.received.length === 0 && view.tally.reporting > 0" :class="$style.meta">記録は届いていません(賛同だけが届いています)。</div>
	<div v-else-if="view.received.length === 0" :class="$style.meta">届いている情報はありません。</div>
	<div v-for="r in view.received" :key="r.origin + r.id" :class="$style.item">
		<div :class="$style.itemHead">
			<b>{{ r.origin }}</b>
			<span :class="$style.badge">{{ categoryLabel(r.category) }}</span>
			<span :class="$style.meta">更新 <MkTime :time="r.updatedAt"/> ・ 期限 <MkTime :time="r.expiresAt" mode="detail"/></span>
		</div>
		<div :class="$style.text">{{ r.note }}</div>
		<div :class="$style.meta">記録の対象: {{ acct(r) }} ({{ r.uri }})</div>
		<Thread :posts="postsFor(r.origin, r.id)" :busy="busy" :send="b => addPost(r.origin, r.id, b)" @unpost="removePost"/>
	</div>

	<div v-if="view.canEndorse" :class="$style.endorse">
		<template v-if="view.endorsement">
			<span v-if="isPast(view.endorsement.expiresAt)" :class="$style.warn">このサーバーの賛同は期限が切れています(配っていません)。もう一度「賛同する」を押すと延びます。</span>
			<span v-else :class="$style.meta">このサーバーは賛同しています ・ 期限 <MkTime :time="view.endorsement.expiresAt" mode="detail"/></span>
			<MkButton v-if="isPast(view.endorsement.expiresAt)" small :disabled="busy" @click="endorse">賛同する</MkButton>
			<MkButton small :disabled="busy" @click="unendorse">賛同をやめる</MkButton>
		</template>
		<template v-else>
			<span :class="$style.meta">このサーバーでも同じ問題を見ているなら、賛同できます。賛同は、承認したサーバーとこのアカウントのサーバーに、サーバー名だけで伝わります(本文は付きません)。</span>
			<MkButton small :disabled="busy" @click="endorse">賛同する</MkButton>
		</template>
	</div>

	<div v-if="!view.remote" :class="$style.meta">このサーバーの利用者についての記録です。このサーバーの利用者は共有できません。</div>

	<details v-if="view.remote" :class="$style.share" :open="view.shared != null || openShare">
		<summary :class="$style.label">このサーバーからの共有</summary>
		<div class="_gaps_s">
			<div :class="$style.warn">
				共有すると、承認したサーバーと、このアカウントのサーバーの運営者に、ここに書いた内容が渡ります(第三者への提供にあたります)。書き手として出るのはサーバー名だけです。
			</div>
			<div v-if="view.shared" :class="$style.meta">
				<template v-if="isPast(view.shared.expiresAt)">期限切れで、配っていません。「更新して共有」を押すと延びます。</template>
				<template v-else>共有中 (版 {{ view.shared.version }}) ・ 期限 <MkTime :time="view.shared.expiresAt" mode="detail"/></template>
			</div>
			<Thread v-if="view.shared && view.self" :posts="postsFor(view.self, view.shared.id)" :busy="busy" :canWrite="!isPast(view.shared.expiresAt)" :send="b => addPost(view!.self, view!.shared!.id, b)" @unpost="removePost"/>
			<MkSelect v-model="category" :items="categoryItems">
				<template #label>種類</template>
			</MkSelect>
			<label :class="$style.label" :for="noteId">内容</label>
			<textarea :id="noteId" v-model="note" :class="$style.textarea" rows="4" :maxlength="2000"></textarea>
			<div v-if="fillNote" class="_buttons">
				<MkButton small :disabled="busy || filling" @click="fillDraft">{{ fillLabel ?? '下書きに入れる' }}</MkButton>
				<span :class="$style.meta">入れた後に、内容と種類を確かめてから共有してください。</span>
				<span v-if="fillError" :class="$style.warn">{{ fillError }}</span>
			</div>
			<div :class="$style.meta">保存すると期限は {{ view.ttlDays }} 日後になります。期限までに更新しなければ、共有は止まります。</div>
			<div class="_buttons">
				<MkButton primary :disabled="busy || filling || note.trim() === ''" @click="share">{{ view.shared ? '更新して共有' : '共有する' }}</MkButton>
				<MkButton v-if="view.shared && !confirmStop" :disabled="busy" danger @click="confirmStop = true">共有を停止</MkButton>
			</div>
			<div v-if="view.shared && confirmStop" class="_gaps_s">
				<div :class="$style.warn">次の同期で相手のサーバーからも消えますが、相手の手元に残っている可能性があります(既に読まれた内容や、相手が保存したものは取り消せません)。</div>
				<div class="_buttons">
					<MkButton danger :disabled="busy" @click="stop">停止する</MkButton>
					<MkButton :disabled="busy" @click="confirmStop = false">やめる</MkButton>
				</div>
			</div>
		</div>
	</details>

	<!-- 失敗はどの操作のものもここに出す (共有の欄は閉じていることがある)。 -->
	<div v-if="error" :class="$style.error">{{ error }}</div>
</div>
</template>

<script lang="ts" setup>
import { ref, computed, onMounted, useId } from 'vue';
import { MkButton, MkSelect, MkTime } from '@/plugin-api.js';
import type { SlotContext } from '@/plugin-api.js';
import { api, acct, categoryLabel, errorMessage, CATEGORIES } from './api.js';
import type { Endorsement, Post, Reporter, Subject, UserView } from './api.js';
import Thread from './Thread.vue';

const props = defineProps<{
	ctx: SlotContext;
	/** Opens the share section from the start (used on abuse report cards, Elythia-Network/elythia#4475). */
	openShare?: boolean;
	/** Reads a draft for the note. Called only when the button is pressed; the draft is appended, never shared by itself. */
	fillNote?: () => Promise<string>;
	/** Label of the button that calls fillNote. */
	fillLabel?: string;
}>();

// 同じページに欄が複数出る (管理ページの一覧で複数の行を開く、通報のカードが並ぶ) ので、
// label と textarea を結ぶ id は欄ごとに変える。
const noteId = `modshare-note-${useId()}`;
const filling = ref(false);
const fillError = ref('');

async function fillDraft() {
	if (props.fillNote == null) return;
	filling.value = true;
	fillError.value = '';
	try {
		const text = (await props.fillNote()).trim();
		// 書いてある内容 (共有中の本文や、読み込みを待つ間に打った文字) は消さず、
		// 末尾に足す。置き換えると、そのまま「更新して共有」で前の本文が失われる。
		if (text === '') {
			fillError.value = '入れる内容がありません (本文の無い通報です)。';
			return;
		}
		const current = note.value.trim();
		if (current.includes(text)) {
			fillError.value = '既に入っています。';
			return;
		}
		const merged = current === '' ? text : `${current}\n\n${text}`;
		// サーバーは文字 (code point) で数えるので、サロゲートペアを割らずに切る
		const chars = Array.from(merged);
		note.value = chars.slice(0, 2000).join('');
		if (chars.length > 2000) fillError.value = '2000文字を超えた分は入れていません。';
	} catch (err) {
		fillError.value = errorMessage(err);
	} finally {
		filling.value = false;
	}
}

const user = computed(() => props.ctx.user);
const view = ref<UserView | null>(null);
const category = ref('spam');
const note = ref('');
const busy = ref(false);
const error = ref('');
const confirmStop = ref(false);

const categoryItems = CATEGORIES.map(c => ({ label: c.label, value: c.value }));

// 共有の欄 (種類と内容) を作り直すのは、初めの読み込みと、共有・停止の後だけ。
// 賛同ややりとりの後に作り直すと、書きかけの内容 (通報から入れた下書きを含む) が
// 黙って消える (Elythia-Network/elythia#4475)。
function fill(v: UserView, resetForm: boolean) {
	view.value = v;
	if (resetForm) {
		category.value = v.shared?.category ?? 'spam';
		note.value = v.shared?.note ?? '';
		fillError.value = '';
	}
	confirmStop.value = false;
}

async function load(resetForm = true) {
	const u = user.value;
	if (u == null) return;
	try {
		fill(await api<UserView>('user', { userId: u.id }), resetForm);
	} catch {
		view.value = null;
	}
}

async function run(fn: () => Promise<unknown>, resetForm = false) {
	busy.value = true;
	error.value = '';
	try {
		await fn();
		await load(resetForm);
	} catch (err) {
		error.value = errorMessage(err);
	} finally {
		busy.value = false;
	}
}

function share() {
	const u = user.value;
	if (u == null) return;
	return run(() => api<Subject>('share', { userId: u.id, category: category.value, note: note.value }), true);
}

function postsFor(origin: string, id: string): Post[] {
	return (view.value?.posts ?? []).filter(p => p.recordOrigin === origin && p.recordId === id);
}

async function addPost(origin: string, id: string, body: string): Promise<boolean> {
	await run(() => api<Post>('post', { recordOrigin: origin, recordId: id, body }));
	return error.value === '';
}

function removePost(id: string) {
	return run(() => api('unpost', { id }));
}

function isPast(t: string): boolean {
	return new Date(t).getTime() <= Date.now();
}

function reporterLabel(r: Reporter): string {
	const kinds = [r.record ? '記録' : null, r.endorsed ? '賛同' : null].filter(x => x != null).join('・');
	return `${r.host}: ${kinds}`;
}

function endorse() {
	const u = user.value;
	if (u == null) return;
	return run(() => api<Endorsement>('endorse', { userId: u.id }));
}

function unendorse() {
	const e = view.value?.endorsement;
	if (e == null) return;
	return run(() => api('unendorse', { id: e.id }));
}

function stop() {
	const s = view.value?.shared;
	if (s == null) return;
	return run(() => api('stop', { id: s.id }), true);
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

.tally {
	display: flex;
	flex-wrap: wrap;
	align-items: baseline;
	gap: 4px 8px;
}

.endorse {
	display: flex;
	flex-wrap: wrap;
	align-items: center;
	gap: 6px 10px;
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
