<!--
SPDX-FileCopyrightText: Elythia-Network
SPDX-License-Identifier: AGPL-3.0-only
-->

<template>
<div :class="$style.root">
	<div :class="$style.label">やりとり ({{ posts.length }})</div>
	<div v-for="p in posts" :key="p.author + p.id" :class="$style.post">
		<div :class="$style.meta">
			<b>{{ p.author }}</b><template v-if="p.own"> (このサーバー)</template> ・ <MkTime :time="p.createdAt"/>
			<button v-if="p.own" class="_textButton" :class="$style.del" :disabled="busy" @click="emit('unpost', p.id)">消す</button>
		</div>
		<div :class="$style.text">{{ p.body }}</div>
	</div>
	<div v-if="canWrite && open" class="_gaps_s">
		<textarea v-model="draft" :class="$style.textarea" rows="3" :maxlength="1000"></textarea>
		<div :class="$style.meta">書き手として出るのはサーバー名だけで、直せません。このサーバーと互いに承認しているサーバー全てに渡り(このサーバーの記録なら、アカウントのサーバーにも)、表示されるのはこの記録を持っているサーバーだけです。</div>
		<div class="_buttons">
			<MkButton small primary :disabled="busy || draft.trim() === ''" @click="submit">書き込む</MkButton>
			<MkButton small :disabled="busy" @click="open = false">やめる</MkButton>
		</div>
	</div>
	<button v-else-if="canWrite" class="_textButton" :class="$style.open" @click="open = true">書き込む</button>
</div>
</template>

<script lang="ts" setup>
import { ref } from 'vue';
import { MkButton, MkTime } from '@/plugin-api.js';
import type { Post } from './api.js';

const props = withDefaults(defineProps<{
	posts: Post[];
	busy: boolean;
	/** Sends a post. 成功したときだけ true を返す (失敗したら下書きを残す)。 */
	send: (body: string) => Promise<boolean>;
	canWrite?: boolean;
}>(), { canWrite: true });
const emit = defineEmits<{ (e: 'unpost', id: string): void }>();

const open = ref(false);
const draft = ref('');

async function submit() {
	if (await props.send(draft.value)) {
		draft.value = '';
		open.value = false;
	}
}
</script>

<style lang="scss" module>
.root {
	display: flex;
	flex-direction: column;
	gap: 6px;
	margin-top: 4px;
	padding-left: 10px;
	border-left: solid 2px var(--MI_THEME-divider);
}

.label {
	opacity: 0.7;
	font-size: 0.85em;
}

.post {
	display: flex;
	flex-direction: column;
	gap: 2px;
}

.meta {
	opacity: 0.6;
	font-size: 0.85em;
	overflow-wrap: anywhere;
}

.text {
	white-space: pre-wrap;
	overflow-wrap: anywhere;
}

.del {
	margin-left: 8px;
}

.open {
	align-self: flex-start;
	font-size: 0.85em;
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
</style>
