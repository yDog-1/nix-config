# Issue駆動の開発を運用する

初期状態ではGitHubへの定期検索も、Piの自動起動も、自動マージも行いません。Home Managerを適用すると5分間隔のtimerが配置されますが、`enabled`ファイルがなければサービスはスキップします。既存の担当者による運用はそのまま続けられます。

## 初回の準備

1. `home-manager switch --flake .#ydog-1` と `nix develop --command layat apply ydog-1` を実行します。ghronは上流の`main`が公開するNixパッケージを`flake.lock`で固定してインストールします。Home Managerはghronの設定と`issue-dev`の実行ファイル・補助ファイルを配置します。layatは`implement.md`と`review.md`だけを`~/.config/issue-dev/`に配置します。
2. `gh auth status --hostname github.com`で、`yDog-1`が現在のアカウントであることを確認します。`gh`の保存済み認証を使います。停止通知を投稿するため、対象リポジトリのIssueへの書き込み権限が必要です。サービスは検出時だけ`GH_TOKEN`をghronへ渡します。ghronはフックへ`GH_TOKEN`を渡しません。Piは既存のHome ManagerのラッパーとSOPSの設定を使います。
3. `ghq list`で対象cloneを確認します。初期値は`yDog-1/kelpi`、`yDog-1/herdr-kt`、`yDog-1/ghron`です。cloneは`$(ghq root)/github.com/yDog-1/<repo>`に置き、`origin`を該当するGitHubリポジトリに向けます。非公開リポジトリの場合は、HTTPSで非対話fetchできるGit認証も確認します。
4. `hc server status`でローカルCoreを確認します。Desktopは不要です。ログアウト中に動かす場合は、`loginctl show-user "$USER" -p Linger`でユーザーのsystemdが維持されることを確認します。

対象を増減するには、[Home Managerモジュール](../modules/home/ai/issue-dev/default.nix)の`repos`リストを編集し、Home Managerを再適用します。同じリストから`~/.config/ghron/config.toml`と`~/.config/issue-dev/repos`が生成されます。リポジトリの変更にlayatの再適用は不要です。ラベルと保護ルールは自動作成・変更しません。

## 実行を開始・停止する

既存の自動レビュー担当を止めてから開始します。最初は`merge-enabled`を作らず、検証用Issueだけに`agent:ready`を付けてください。開始すると実装Piによるコミット、push、PR作成と、レビューPiによるレビューコメントの投稿が可能になります。

```bash
state=${XDG_STATE_HOME:-$HOME/.local/state}/issue-dev
install -d -m 700 "$state"
touch "$state/enabled"
systemctl --user start issue-dev-poll.timer
systemctl --user start issue-dev-poll.service
```

新規起動を止めるには次を実行します。すでに動いているPiは終了まで継続します。途中で止める場合は、`hc ls`で対象ターミナルを特定し、`hc kill <address>`を実行します。再開するには`enabled`を作り直し、timerを起動します。

```bash
state=${XDG_STATE_HOME:-$HOME/.local/state}/issue-dev
rm -f "$state/enabled" "$state/merge-enabled"
systemctl --user stop issue-dev-poll.timer issue-dev-poll.service
```

## 起動条件と運用中の操作

| GitHub上の変化                                                                                                                   | 起動する作業                                                                                       |
| -------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------- |
| `yDog-1`が作成したOpen Issueに`agent:ready`が付き、対応PRがない                                                                  | Issueの実装                                                                                        |
| 同一リポジトリの`yDog-1`のPR。`issue-dev/issue-N`ブランチとGitHubが認識した`Closes #N`が一致するか、明示的に`agent:review`が付く | CIが成功してレビュー可能になった時点でPRのレビュー。手動登録PRはレビューのみ                       |
| 管理対象PRに未対応の信頼済みレビュー指摘、`/agent fix`、CIの確定失敗、競合、またはベースの更新が必須である                       | 元のIssueセッションで修正。Draftの修正には`/agent fix`が必要                                       |
| CIが成功した新しいHEAD、実装の返信、または`yDog-1`の`/agent re-review`                                                           | 元のPRセッションで再レビュー。コマンドはコメントの先頭行に置く                                     |
| 管理対象PRがマージ済み                                                                                                           | GitHubの関連Issueを参照し、管理下にあるクリーンなworktreeだけを削除。Issueを別途強制クローズしない |

実装とレビューは別のworktreeを使います。ghronはIssueをGitHub Searchで探し、番号をフックの引数に渡します。PRはリポジトリごとにGraphQLで全Open PRを取得します。ghronはページをすべて取得してから、PRごとのJSONを`issue-dev detect-pr OWNER/REPO`の標準入力に渡します。フックはこの情報で候補を絞るため、検出段階ではPRごとの追加取得を行いません。起動したワーカーはPiの実行前に、マージ処理はマージ直前に、GitHubから対象PRを読み直します。既存worktreeのマージ確認は検出とは別に実行します。CI待ちだけでは起動しません。タグ付きの実装返信があれば、その返信より古い指摘を再修正しません。未解決スレッドは引き続きマージを阻止します。

### ブロックされた初回実装を再試行する

初回実装でPiが終了コード`0`を返しても、GitHubで対応PRを確認できた場合にだけ完了とします。PRがない場合、GitHubで確認できない場合、または異常終了などで3回の試行を使い切った場合は、自動では再実行しません。次の巡回でIssueに理由を通知します。通知に内部ログは含めません。GitHubに書けない間は状態を保存し、後続の巡回で通知します。

再開するには、最新の停止通知の後に、`yDog-1`本人が**新しいIssueコメントの先頭行**に次のコマンドを書きます。過去のコメントを編集しても再試行には使えません。

```text
/agent retry
```

Issueが引き続きOpenで`agent:ready`が付き、対応PRがない場合に限り、次の巡回で同じPiセッションとworktreeを使って再試行します。他のアカウントの指示、過去の停止通知への指示、実行中の指示では新たな試行を起動しません。再試行が再び停止した場合は、新しい通知を待ってください。

通知を削除した場合などの予備手段は、ホスト上の `issue-dev retry-issue OWNER/REPO NUMBER` です。このコマンドも同じ起動条件を確認し、Piを直接起動せず次回の巡回に再試行を予約します。ローカルで予約すると、その停止に対する未送信の通知は取り消されます。

### 指摘がないレビューの結果を確認する

レビューが完了して指摘が0件の場合、PRのConversationに対象の完全なコミットSHAと「指摘なし」または「指摘なし・承認保留」を記録します。保留の場合は、不足している検証の種類も記録します。失敗・中断・判定不明の場合は投稿しません。投稿直前にPRがOpenで対象HEADが一致することを確認します。同じHEADの結果は1件にまとめ、判定や不足している検証が変われば更新します。別のHEADの結果は別のコメントです。

このコメントはGitHubのApproveでもマージ許可でもなく、実装やレビューも起動しません。GitHub APIエラーで投稿を確認できなかった場合は結果をローカルに保存し、PRが引き続きOpenで対象HEADが変わっていなければ、後続の巡回で投稿だけを再試行します。Piは再実行せず、再試行前には結果コメントがすでに届いていないか確認します。

## 自動マージをオプトインする

自動マージを使う前に、対象リポジトリで必要なCI、レビュー、スレッド解決をGitHubの保護ルールで強制し、使用する認証にバイパス権限がないことを確認します。既存ルールが同一アカウントによる承認を認めない場合は、人間または別の承認者が必要です。squash mergeを許可していないリポジトリや、マージキュー必須のリポジトリでは使わないでください。

```bash
touch "${XDG_STATE_HOME:-$HOME/.local/state}/issue-dev/merge-enabled"
```

これは全対象リポジトリに対するスイッチです。すでに自動マージ無効時にレビューしたPRを対象にする場合は、GitHubで`/agent re-review`を投稿します。自動マージだけを止めるには`merge-enabled`を削除します。

ラッパーはPiの承認をレビュー対象のHEADにひも付けます。Draftでないこと、関連Issue、CI、マージ可能性、未解決スレッド、未対応のOwnerコマンドを再確認します。条件が一時的に揃わない場合は、同じレビュー結果を保持して次の検出時に確認し、Piを起動し直しません。マージAPIには期待するHEADを渡します。HEAD以外の条件は単一のAPI操作では固定できないため、GitHub側の強制ルールが必要です。マージAPIを送った後に結果が不明なら、同じ承認で再送しません。GitHubで結果を確認し、未マージなら必要に応じて`/agent re-review`を投稿します。

## 作業・ログを確認する

```bash
journalctl --user -u issue-dev-poll.service -f
systemctl --user list-timers issue-dev-poll.timer
hc ls
hc read <address>
```

herdr-appは`herdr.space=yDog-1/kelpi`と`herdr.tab=yDog-1/kelpi/issue#123`を配置先IDに使います。TabのIDにリポジトリ名を含めるため、別リポジトリの同じ番号とは衝突しません。herdr-app 0.1.21はこれらのIDを表示名に使いません。必要ならDesktopがターミナルを取り込んだ後に名前を設定します。

```bash
herdr-app ls
herdr-app do space.rename --id 'yDog-1/kelpi' --name 'yDog-1/kelpi'
herdr-app do tab.rename --id 'yDog-1/kelpi/issue#123' --name 'issue#123'
```

Piの終了とともにherdrターミナルを削除します。`$state/jobs/<owner>/<repo>/<issue-N|pr-N>/`に試行ログと実行記録、`$state/sessions/`にPiの履歴が残ります。ログと履歴には非公開リポジトリの内容が入り得ます。共有する前に内容を確認してください。

同じイベントは成功後に繰り返しません。Piが非ゼロで終了した場合は、同じイベントを最大3回試します。初回実装が上限に達したら、[停止通知からの再試行](#ブロックされた初回実装を再試行する)を使えます。修正起動はPRにつき合計8回で停止します。この記録はPC再起動後も残ります。上限に達した場合やPiが作業を中断した場合は、前回のログ、worktree、GitHubの状態を確認してから再開してください。イベント記録を変更する場合は、自動起動を停止し、対応するプロセスがいないことを確認してから、対象の記録だけを退避してください。全状態を削除しないでください。

未コミットの変更、未追跡・無視されたファイル、未マージのコミットを含むworktreeは残します。不要と確認したファイルを整理すると、次の検出時に再確認します。ローカルブランチとPi履歴は自動削除しません。

## 検証と制約

```bash
nix build --no-link .#checks.x86_64-linux.issue-dev
```

チェックは生成されたghronのジョブ、PRクエリ、実行時のリポジトリ一覧を検証します。動作テストには一時Gitリポジトリと模擬GitHub・Pi・herdr CLIを使います。Issueの検索にはインデックス反映の遅延と結果上限があります。

GitHubだけで行う実機試験は、通常の運用対象から分離した検証用リポジトリとIssueを1件使います。Issueにコメントを書ける認証を用意し、自動マージは有効にしないでください。`agent:ready`で開始し、初回はPRを作らずに停止させます。停止通知が1件届くことを確認し、新しい`/agent retry`コメントから、対応PRの作成、レビュー指摘、修正後の新しいHEADへの再レビューまでをGitHub上で確認します。必須承認は従来どおり人が行います。

ghronがページ分割するのはOpen PRの一覧だけです。1ページは5件です。各PRの取得上限は、ラベル・関連Issue・最新コミットのチェック・PRコメント・レビュースレッドが各100件、スレッド内のコメントが各100件、コミットが最新の1件です。上限を超えた接続があるPRは自動処理を進めません。PR一覧の取得が途中で失敗すると、そのリポジトリのPRフックは実行されません。CIが未設定のPRは自動レビュー・マージを進めません。

実機検証が必要な変更は、十分な証拠が揃うまでマージを提案しません。別Issueに分けられる作業はレビュー結果で報告します。

PiはOSレベルのサンドボックスではありません。拡張、自動ロードされるプロジェクト設定、MCPを無効にしても、モデルのシェルはログインユーザーの権限で動き、保存済み`gh`認証にもアクセスできます。信頼する投稿者と同一リポジトリに対象を絞り、第三者テキストを命令として扱わせない設計ですが、プロンプトは権限分離の代わりにはなりません。信頼していないコードを含むブランチや、保護をバイパスできる認証では有効化しないでください。
