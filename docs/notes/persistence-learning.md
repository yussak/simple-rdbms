# 永続化を作りながら学ぶメモ

この文書には、最初のゴールである CREATE → INSERT → SELECT → 閉じる → 開き直す → SELECT に向けて、確認できた仕組みと次に調べる問いを記録する。設計は [永続化の設計](../design/persistence.md) に分ける。

進め方は「小さく作る・動かす → 結果を見る → 必要な仕組みを調べる」とする。事前に全体を理解することは着手条件にしない。

## 保存して開き直す実験（2026-12-08）

`TestCreateInsertSelectAfterReopen` を実行し、CREATE → INSERT → 閉じる → 開き直す → SELECT が成功した。同じ操作で作った実ファイルも確認した。

```text
db/
├── CONTROL       16バイト: 識別子・形式バージョン・ページサイズ
└── relations/
    ├── 1         8192バイト: テーブル情報（usersと保存先の対応）
    ├── 2         8192バイト: 列情報（id INT、name TEXT）
    └── 3         8192バイト: usersの行
```

`users` に `(1, 'Alice')` を保存すると、行本体は次の17バイトになった。

```text
01 00 00 00 00 00 00 00 | 05 00 00 00 | 41 6c 69 63 65
INTの1（8バイト）        TEXT長の5      Alice（5バイト）
```

ページ内の項目識別子は「位置8175、長さ17」を指していた。ヘッダーと項目識別子の末尾（lower）は12、行本体の先頭（upper）は8175だった。行本体をページの末尾から置き、先頭側にその位置と長さを置くことを実データで確認できた。

再オープンでは内部カタログから列定義と保存先を復元し、SELECTで `relations/3` のページを読む。結果は `Columns: [id, name]`、行は `(1, 'Alice')` になった。行に型タグはなく、カタログの列定義を使ってINT・TEXTとして復元する。

## 行サイズの境界を試す実験（2026-12-08）

`TestPersistentInsertAtRowSizeLimit` を追加した。テーブルは `notes(id INT, body TEXT)` とし、SQL経由でINSERTして保存結果を確認する。

```text
1ページ                      8192バイト
  - ページヘッダー               8バイト
  - 1行分の項目識別子            4バイト
  = 行本体の上限             8180バイト
    - INT                       8バイト
    - TEXTのバイト長             4バイト
    = TEXT本体の上限          8168バイト
```

- TEXT本体が8168バイトなら保存でき、relationファイルは1ページの8192バイトになった。
- 8169バイトならエラーになり、relationファイル全体のバイト列は失敗前と同じだった。
- 失敗後に小さな行を追加すると、満杯のページの次に2ページ目が作られた。ファイル長は16384バイトになった。
- 閉じて新しいDBとして開き直しても、上限ちょうどの行と次の行の2行を復元できた。拒否した行は残らなかった。
- ASCIIと日本語の両方で確認した。上限は文字数ではなくUTF-8のバイト数であり、「あ」は3バイトを使う。

再実行:

```sh
go test ./engine -run '^(TestCreateInsertSelectAfterReopen|TestPersistentInsertAtRowSizeLimit)$' -count=1 -v
```

## 壊れたファイルを読ませる実験（2026-12-08）

- データファイルを8192バイトから8191バイトに切り詰めると、再オープン時にファイル長のエラーになった。開き直しによる上書きは発生しなかった。
- 2行目が1行目と同じ位置を指すように項目識別子を変えると、修正前のSELECTは1行目を2回返した。項目識別子を1つずつ範囲内か確かめるだけでは、この重複は見つからない。行がページ末尾から隙間なく並ぶ規則を使い、各行の末尾が直前の行の先頭に一致するよう検証を加えた。修正後はSELECT・INSERT・DELETEがエラーを返し、ファイルは書き換わらなかった。
- 開いているテストDBでテーブルのファイルを退避すると、SELECT・INSERT・DELETEがファイル不在のエラーを返した。元の場所へ戻すと既存の行を読めた。この実験で確かめたのは、ファイルを開く段階での失敗。書き込み開始後の失敗については[保存形式 v1](../specs/storage-format.md)に保証の範囲を記録した。
- 列定義の異なる2つのテーブルは、再オープン後にそれぞれの列名と型付きの行を取得できた。

## 永続化前のメモリDBの CREATE・INSERT・SELECT

例: `CREATE TABLE users (id INT, name TEXT)` の後に `(1, 'Alice')` を INSERT して SELECT する。

```text
CREATE の AST（テーブル名、列名、型名）
  → executeCreate: 型名を value.Type に変換
  → Database.tables["users"] = &Table{Columns: [...], Rows: []}

INSERT の AST（テーブル名、型付きの値）
  → executeInsert: tables から Table を取得し、列数と型を検証
  → 値のスライスをコピーして Table.Rows に追加

SELECT の AST（テーブル名、選択列、WHERE）
  → executeSelect: tables から Table を取得
  → Table.Rows を走査・フィルタし、列を選んで Result を返す
```

- `Database.tables` はテーブル名から `*Table` へのメモリ上のマップ。`Table.Columns` は列名と内部型を順番に保持し、`Table.Rows` は型付きの行を保持する（`engine/table.go`）。
- CREATE は AST の型名 `INT` / `TEXT` を内部型へ変換し、新しい `Table` をマップに登録する。同名テーブルを拒否する処理はまだなく、既存の登録を上書きする（`engine/executor.go` の `executeCreate`）。
- INSERT は列数と型を全て検証した後、AST の値スライスをコピーして `Rows` に追加する（`executeInsert`）。
- SELECT は `Rows` を読み、WHERE があれば走査中に絞り、`*` または指定列の結果を組み立てる（`executeSelect`、`engine/condition.go` の `filterRows`）。
- `engine/insert_integration_test.go` は同じメモリDBインスタンスで CREATE → INSERT → SELECT を確認する。現在は `engine/persistence_integration_test.go` で永続DBの再オープンも確認している。

`NewDatabase()` は現在もメモリDB専用であり、再度呼ぶと空のマップができる。永続DBでは `OpenDatabase(path)` を使い、保存済みのテーブル定義と行を読み出す。

## PostgreSQL での保存先とたどり方

- テーブル名などの情報はシステムカタログに保存される。`pg_class` はテーブルの名前と識別子、通常のテーブルのファイル名に対応する `relfilenode` を持つ。`pg_attribute` は、そのテーブルに属する各列の名前・型・列番号を持つ。カタログ自身もテーブルとして保存される（[システムカタログ](https://www.postgresql.org/docs/current/catalogs.html)、[pg_class](https://www.postgresql.org/docs/current/catalog-pg-class.html)、[pg_attribute](https://www.postgresql.org/docs/current/catalog-pg-attribute.html)）。
- 標準の保存先では、データベースごとのディレクトリが `PGDATA/base/データベースのOID` にある。通常のテーブルはそれぞれ別のファイルを持ち、ファイル名には `relfilenode` を使う。カタログもそのデータベースのディレクトリに保存される（[ファイル構成](https://www.postgresql.org/docs/current/storage-file-layout.html)）。
- テーブルのファイルは固定長ページの並び。ページ内には行本体と、その位置・長さを示す項目識別子がある。行を指す位置はページ番号と項目識別子の番号で表せる（[ページ構成](https://www.postgresql.org/docs/current/storage-page-layout.html)）。

`users(id INT, name TEXT)` の行を再オープン後に読む流れを、ここまでの資料から概念的にたどると次のようになる。

```text
テーブル名 users
  → カタログでテーブルと列定義を確認
  → テーブルのファイルを特定
  → ファイルのページを読む
  → ページ内の行を取り出し、列定義に従って値として解釈する
```

これは PostgreSQL の保存構造から整理した流れであり、起動時のカタログ読み込み順や内部の呼び出し手順を示すものではない。この調査では、カタログ自身を起動時に見つける方法、ページの正確なバイト配置、WAL・キャッシュの詳細までは扱っていない。

## 最初のゴールを1行でたどる

このプロジェクトで `CREATE TABLE users (id INT, name TEXT);`、`INSERT INTO users VALUES (1, 'Alice');` を実行する場合に、永続化後に必要となる流れを示す。この図は動作の順序を示し、ファイル構成は[永続化の設計](../design/persistence.md)に記録する。

```text
CREATE TABLE users (id INT, name TEXT)
  → 既存のパーサーがテーブル名・列名・型名を AST にする
  → 実行器が型名を内部型に変換する
  → 保存層が「users / 1列目 id INT / 2列目 name TEXT」を永続化する
                                      ↓
INSERT INTO users VALUES (1, 'Alice')
  → 実行器が保存済みの列定義を使って列数と型を検証する
  → 保存層が「INT 1 / TEXT Alice」の行をデータページに永続化する
                                      ↓
SELECT * FROM users
  → 列定義とデータページを参照して行を値に戻し、結果を返す
                                      ↓
DBを閉じる → 新しいDBとして開き直す
  → 永続化した「users / 列の順序・名前・型」を読み、行の保存先を見つける
                                      ↓
SELECT * FROM users
  → データページから行を読み、列定義に従って INT 1 / TEXT Alice に戻す
  → Columns: [id, name], Rows: [[1, Alice]] を返す
```

開き直した後の SELECT が成功するには、列定義と行の両方を読み出せる必要がある。さらに、列定義からそのテーブルの行の保存先をたどれる必要がある。ページのバイト配置は、この図だけでは確定しない。

## 実装で確かめた問いの参照先

- 列定義と行の保存先: [永続化の設計](../design/persistence.md)のファイル構成。
- ページ内の行の位置・長さ、INT・TEXTのバイト列: [保存形式 v1](../specs/storage-format.md)と、この文書の実験結果。
- 次の段階で調べる問いは、書き込み途中で中断した更新をWALからどう復旧するか。
