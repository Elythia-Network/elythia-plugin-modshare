/*
 * SPDX-FileCopyrightText: Elythia-Network
 * SPDX-License-Identifier: AGPL-3.0-only
 */

import { definePlugin } from '@/plugin-api.js';
import { initApi } from './api.js';
import AdminPage from './AdminPage.vue';
import UserPanel from './UserPanel.vue';
import ReportPanel from './ReportPanel.vue';

export default definePlugin({
	name: 'modshare',

	// ページは setup ではなくここで宣言する。ルーターはモジュール読み込み時に
	// 現在の URL を解決するので、setup で登録すると直接開いたときに 404 になる。
	pages: [
		{
			path: '/',
			component: AdminPage,
			admin: true,
			navTitle: 'モデレーション情報の共有',
			navIcon: 'ti ti-share',
		},
	],

	setup(host) {
		initApi(host.api);

		// ユーザーのモデレーション画面に出す。描画されることは権限の保証では
		// ないので、ルートはサーバー側でモデレーターかを確かめている。
		host.slot('admin:user', { component: UserPanel });
		// 通報のカードにも、対象のアカウントの欄を出す (Elythia-Network/elythia#4475)
		host.slot('admin:abuse-report', { component: ReportPanel });
	},
});
