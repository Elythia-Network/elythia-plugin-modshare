<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<div class="_gaps_m" :class="$style.root">
	<div v-if="loadError" :class="$style.error">{{ loadError }}</div>
	<MkLoading v-else-if="!state || !draft"/>

	<template v-else>
		<div v-if="!state.canEdit" :class="$style.note">相手の承認と設定を変えられるのは管理者だけです。ここでは見るだけです。</div>
		<div :class="$style.note">
			承認したElythiaのサーバー同士で、リモートのアカウントについてのモデレーションの記録を共有します。届いた記録はユーザーのモデレーション画面に助言として出すだけで、凍結などの操作はしません。
			記録の共有は、ユーザーのモデレーション画面か、下の「他のサーバーから届いた記録」の行を開いて行います。
		</div>

		<MkFolder :defaultOpen="true">
			<template #label>相手のサーバー (承認済み {{ state.approved }})</template>
			<div class="_gaps_s">
				<div :class="$style.note">
					「連合している」ことは信頼の代わりになりません。相手から初めて届いたものは保留として並ぶので、運営者が判断してください。
					承認した相手には、このサーバーの記録を全て渡し、相手からの記録を表示します。承認していない相手には、その相手のサーバーのアカウントについての記録だけを渡します。
				</div>
				<div v-if="state.canEdit" class="_gaps_s">
					<MkInput v-model="newHost" type="text" placeholder="remote.example">
						<template #label>サーバーを足す</template>
					</MkInput>
					<div class="_buttons">
						<MkButton :disabled="busy || newHost.trim() === ''" @click="setPeer(newHost, 'approved')">承認する</MkButton>
					</div>
				</div>
				<div v-if="state.peers.length === 0" :class="$style.note">まだありません。</div>
				<div v-for="p in state.peers" :key="p.host" :class="$style.row">
					<div :class="$style.rowHead">
						<b>{{ p.host }}</b>
						<span :class="[$style.badge, $style['st_' + p.status]]">{{ statusLabel(p.status) }}</span>
						<span v-if="p.status === 'approved'" :class="$style.note">届いている記録 {{ p.received }} 件 ・ 賛同 {{ p.endorsements }} 件 ・ 投稿 {{ p.posts }} 件</span>
						<span v-if="p.lastSyncedAt" :class="$style.note">記録の最後の同期 <MkTime :time="p.lastSyncedAt"/></span>
						<span v-else :class="$style.note">初めて見た日時 <MkTime :time="p.firstSeenAt"/></span>
					</div>
					<div v-if="infos[p.host]" :class="$style.note">
						<template v-if="infos[p.host].hasPluginUnknown">このプラグインを入れているか確かめられませんでした。</template>
						<template v-else-if="!infos[p.host].hasPlugin">このプラグインを入れていないようです。</template>
						<template v-if="infos[p.host].known">
							相手の利用者からのフォロー {{ infos[p.host].followingCount }} ・ このサーバーの利用者からのフォロー {{ infos[p.host].followersCount }} ・ 見えている利用者 {{ infos[p.host].usersCount }} ・ 投稿 {{ infos[p.host].notesCount }}
						</template>
						<template v-else>このサーバーは相手を知りません (連合したことがありません)。</template>
					</div>
					<div class="_buttons">
						<MkButton small :disabled="busy" @click="loadInfo(p.host)">判断の材料を見る</MkButton>
						<template v-if="state.canEdit">
							<MkButton v-if="p.status !== 'approved'" small primary :disabled="busy" @click="setPeer(p.host, 'approved')">承認</MkButton>
							<MkButton v-if="p.status !== 'pending'" small :disabled="busy" @click="setPeer(p.host, 'pending')">保留に戻す</MkButton>
							<MkButton v-if="p.status !== 'rejected'" small danger :disabled="busy" @click="setPeer(p.host, 'rejected')">拒否</MkButton>
							<MkButton small :disabled="busy" @click="setPeer(p.host, '')">一覧から消す</MkButton>
						</template>
					</div>
				</div>
				<div v-if="peerError" :class="$style.error">{{ peerError }}</div>
			</div>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>他のサーバーから届いた記録</template>
			<ReceivedList :origins="approvedHosts"/>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>このサーバーが共有している記録 ({{ state.shared.length }})</template>
			<div class="_gaps_s">
				<div :class="$style.note">期限が過ぎた記録は配るのをやめています。まだ有効なら更新してください。「共有を停止」すると次の同期で相手からも消えますが、相手の手元に残っている可能性があります。</div>
				<div v-if="state.shared.length === 0" :class="$style.note">まだありません。</div>
				<div v-for="s in state.shared" :key="s.id" :class="$style.row">
					<div :class="$style.rowHead">
						<b>{{ acct(s) }}</b>
						<span :class="$style.badge">{{ categoryLabel(s.category) }}</span>
						<span v-if="s.expired" :class="$style.error">期限切れ (配布を止めています)</span>
						<span v-else-if="s.expiring" :class="$style.warn">まもなく期限切れ</span>
						<span :class="$style.note">期限 <MkTime :time="s.expiresAt" mode="detail"/></span>
					</div>
					<div :class="$style.text">{{ s.note }}</div>
					<div class="_buttons">
						<MkButton small :disabled="busy" @click="renew(s.id)">期限を延ばす</MkButton>
						<MkButton v-if="stopping !== s.id" small danger :disabled="busy" @click="stopping = s.id">共有を停止</MkButton>
						<template v-else>
							<MkButton small danger :disabled="busy" @click="stop(s.id)">停止する</MkButton>
							<MkButton small :disabled="busy" @click="stopping = ''">やめる</MkButton>
						</template>
					</div>
				</div>
				<div v-if="sharedError" :class="$style.error">{{ sharedError }}</div>
			</div>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>このサーバーの賛同 ({{ state.endorsed.length }})</template>
			<div class="_gaps_s">
				<div :class="$style.note">他のサーバーの記録に、このサーバーも同じ問題を見ていると伝えるものです。賛同はユーザーのモデレーション画面か、「他のサーバーから届いた記録」の行を開いて行います。期限は記録と同じです。</div>
				<div v-if="state.endorsed.length === 0" :class="$style.note">まだありません。</div>
				<div v-for="e in state.endorsed" :key="e.id" :class="$style.row">
					<div :class="$style.rowHead">
						<b>{{ acct(e) }}</b>
						<span v-if="e.expired" :class="$style.error">期限切れ (配布を止めています)</span>
						<span v-else-if="e.expiring" :class="$style.warn">まもなく期限切れ</span>
						<span :class="$style.note">期限 <MkTime :time="e.expiresAt" mode="detail"/></span>
					</div>
					<div class="_buttons">
						<MkButton small :disabled="busy" @click="renewEndorsement(e.id)">期限を延ばす</MkButton>
						<MkButton small danger :disabled="busy" @click="unendorse(e.id)">賛同をやめる</MkButton>
					</div>
				</div>
				<div v-if="endorsedError" :class="$style.error">{{ endorsedError }}</div>
			</div>
		</MkFolder>

		<MkFolder :defaultOpen="true">
			<template #label>設定</template>
			<div class="_gaps_s">
				<MkInput v-model="draft.ttlDays" type="number" :min="1" :max="730" :disabled="!state.canEdit">
					<template #label>記録の期限 (日)</template>
					<template #caption>共有や更新から、この日数が過ぎると配るのをやめ、相手からも消えます。放っておかれた記録が効き続けないようにするためです。</template>
				</MkInput>
				<div class="_buttons">
					<MkButton primary :disabled="busy || !state.canEdit" @click="save">保存</MkButton>
				</div>
				<div v-if="saveError" :class="$style.error">{{ saveError }}</div>
				<div v-else-if="saved" :class="$style.ok">保存しました</div>
			</div>
		</MkFolder>
	</template>
</div>
</template>

<script lang="ts" setup>
import { computed, ref, onMounted } from 'vue';
import { MkInput, MkButton, MkFolder, MkLoading, MkTime } from '@/plugin-api.js';
import { api, acct, categoryLabel, errorMessage, statusLabel } from './api.js';
import type { PeerInfo, Settings, State } from './api.js';
import ReceivedList from './ReceivedList.vue';

const state = ref<State | null>(null);
const draft = ref<Settings | null>(null);
const infos = ref<Record<string, PeerInfo>>({});
const newHost = ref('');
const stopping = ref('');
const approvedHosts = computed(() => (state.value?.peers ?? []).filter(p => p.status === 'approved').map(p => p.host));
const loadError = ref('');
const peerError = ref('');
const sharedError = ref('');
const endorsedError = ref('');
const saveError = ref('');
const saved = ref(false);
const busy = ref(false);

function apply(s: State) {
	state.value = s;
	draft.value = { ...s.settings };
}

async function load() {
	try {
		apply(await api<State>('admin/state'));
	} catch (err) {
		loadError.value = errorMessage(err);
	}
}

async function run(setError: (m: string) => void, fn: () => Promise<void>) {
	busy.value = true;
	setError('');
	try {
		await fn();
	} catch (err) {
		setError(errorMessage(err));
	} finally {
		busy.value = false;
	}
}

function setPeer(host: string, status: string) {
	return run(m => { peerError.value = m; }, async () => {
		apply(await api<State>('admin/peer', { host, status }));
		if (status === 'approved') newHost.value = '';
	});
}

function loadInfo(host: string) {
	return run(m => { peerError.value = m; }, async () => {
		infos.value = { ...infos.value, [host]: await api<PeerInfo>('admin/peer-info', { host }) };
	});
}

function renew(id: string) {
	return run(m => { sharedError.value = m; }, async () => {
		await api('renew', { id });
		await load();
	});
}

function stop(id: string) {
	return run(m => { sharedError.value = m; }, async () => {
		await api('stop', { id });
		stopping.value = '';
		await load();
	});
}

function renewEndorsement(id: string) {
	return run(m => { endorsedError.value = m; }, async () => {
		await api('endorsement/renew', { id });
		await load();
	});
}

function unendorse(id: string) {
	return run(m => { endorsedError.value = m; }, async () => {
		await api('unendorse', { id });
		await load();
	});
}

function save() {
	const d = draft.value;
	if (!d) return;
	saved.value = false;
	return run(m => { saveError.value = m; }, async () => {
		// MkInputのnumberは空欄でnullやNaNになることがある。サーバーは今の設定の
		// 上に重ねるので、nullだと前の値が黙って残る。有限でない値は0に寄せ、
		// サーバーの検査で弾かせる。
		const n = Number(d.ttlDays);
		apply(await api<State>('admin/settings', { settings: { ...d, ttlDays: Number.isFinite(n) ? n : 0 } }));
		saved.value = true;
	});
}

onMounted(load);
</script>

<style lang="scss" module>
.root {
	padding: 16px;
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

.st_approved {
	color: var(--MI_THEME-success);
}

.st_rejected {
	color: var(--MI_THEME-error);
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
	overflow-wrap: anywhere;
}

.warn {
	color: var(--MI_THEME-warn);
	overflow-wrap: anywhere;
}

.ok {
	color: var(--MI_THEME-success);
}
</style>
