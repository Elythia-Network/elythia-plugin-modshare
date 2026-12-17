<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<UserPanel v-if="user" :ctx="{ user }" :openShare="true" :fillNote="reportComment" fillLabel="通報の内容を下書きに入れる"/>
</template>

<script lang="ts" setup>
import { ref, onMounted } from 'vue';
import type { SlotContext, SlotUser } from '@/plugin-api.js';
import { coreApi } from './api.js';
import UserPanel from './UserPanel.vue';

/*
 * 通報のカード (admin:abuse-report) に、通報の対象のアカウントの欄を出す
 * (Elythia-Network/elythia#4475)。中身はユーザーのモデレーション画面と同じ
 * UserPanel で、共有の欄を初めから開き、通報の本文を下書きに入れる (書いてある内容の
 * 末尾に足す) ボタンを足す。
 *
 * 枠は畳まれたカードでは描画されず、開いたときに描画される。開き直すと描画し直す
 * ことがあるので、毎回読み直す。
 */

const props = defineProps<{ ctx: SlotContext }>();

const user = ref<SlotUser | null>(null);

// 通報の本文は枠に渡らないので、押したときだけ本体に聞く。admin/abuse-user-reports は
// Elythia 独自の reportId でその 1 件だけを返す (Elythia-Network/elythia#2868)。
type AbuseReport = { id: string; comment: string };

async function reportComment(): Promise<string> {
	const id = props.ctx.report?.id;
	if (id == null) throw new Error('通報が分かりません');
	const report = (await coreApi<AbuseReport[]>('admin/abuse-user-reports', { reportId: id })).at(0);
	if (report === undefined) throw new Error('通報が見つかりませんでした');
	return report.comment;
}

onMounted(async () => {
	const targetUserId = props.ctx.report?.targetUserId;
	if (targetUserId == null) return;
	try {
		const u = await coreApi<{ id: string; username: string; host: string | null }>('users/show', { userId: targetUserId });
		user.value = { id: u.id, username: u.username, host: u.host };
	} catch {
		// 対象が消えているなどで引けなければ、何も出さない (本体のカードの邪魔をしない)
		user.value = null;
	}
});
</script>
