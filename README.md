# GitHub Repo Mining Tool

GitHub上のリポジトリからPull Request (PR) データを収集し、CSVファイルとして出力するツールです。
GitHub GraphQL APIを使用し、大量のPRがある場合でも期間を自動分割して全件取得を試みます。また、Discordへの進捗通知機能も備えています。

## 機能

*   **複数リポジトリ対応**: 指定したリストファイルから複数のリポジトリを順次処理します。
*   **自動期間分割**: GraphQL APIの制限（1クエリあたり1000件）を回避するため、PR数が多い期間は自動的に期間を細分化して取得します。
*   **レート制限ハンドリング**: APIのレート制限（Secondary Rate Limit含む）を検知し、自動的に待機・リトライを行います。
*   **Discord通知**: マイニングの進捗、完了、エラーをDiscord Webhook経由で通知します。

## 必要要件

*   Go (1.20+ 推奨)
*   GitHub Personal Access Token (ClassicでもFine-grainedでも可)
    *   権限: `repo` (privateリポジトリの場合), `public_repo` (publicのみの場合) など

## セットアップ

1.  **リポジトリのクローン**
    ```bash
    git clone <your-repo-url>
    cd <your-repo-dir>
    ```

2.  **依存関係のインストール**
    ```bash
    go mod download
    ```

3.  **環境変数の設定**
    `.env` ファイルを作成し、GitHubトークンと（任意で）Discord Webhook URLを設定します。

    ```bash
    # .env
    GITHUB_TOKEN=your_github_token_here
    DISCORD_WEBHOOK_URL=your_discord_webhook_url_here
    ```

4.  **リポジトリリストの作成**
    取得したいリポジトリを `repositories.txt` に1行1つ記述します（`所有者/リポジトリ名` の形式）。

    ```text
    # repositories.txt
    google/go-github
    k3s-io/k3s
    ```

## 使い方

以下のコマンドで実行します。

```bash
go run main.go
```

### オプション

コマンドライン引数で動作をカスタマイズできます。

| フラグ | デフォルト値 | 説明 |
| :--- | :--- | :--- |
| `-repos` | `repositories.txt` | リポジトリリストファイルのパス |
| `-out` | `prs.csv` | 出力するCSVファイルのパス |
| `-since` | `2020-01-01` | 取得開始日 (YYYY-MM-DD) |
| `-until` | `2025-12-31` | 取得終了日 (YYYY-MM-DD) |
| `-threshold` | `900` | 期間分割を行う件数の閾値（< 1000） |

**実行例:**
```bash
go run . -repos my_repos.txt -out result.csv -since 2023-01-01 -until 2023-12-31
```

## 出力フォーマット (CSV)

出力されるCSVには以下のカラムが含まれます。

*   `repo_name`: リポジトリ名 (owner/repo)
*   `pr_id`: PRのGlobal ID
*   `pr_number`: PR番号
*   `author_login`: 作成者のユーザー名
*   `opened_at`: 作成日時
*   `closed_at`: クローズ日時
*   `merged`: マージされたかどうか (true/false)
*   `merged_at`: マージ日時
*   `additions`: 追加行数
*   `deletions`: 削除行数
*   `changed_files`: 変更ファイル数
*   `commits`: コミット数

## 注意事項

*   **APIレート制限**: 大量のリポジトリや長期間を指定する場合、GitHub APIのレート制限にかかることがあります。ツールは自動的に待機しますが、完了まで時間がかかる場合があります。
