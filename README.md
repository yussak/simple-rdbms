# simple-rdbms

学習目的で RDBMS をゼロから自作するプロジェクト。
外部のデータベースライブラリには頼らず、ストレージ層からクエリ実行までを Go で実装していく。

## 現在の構成

- `lexer` / `parser`: SQL をトークンと AST に変換する。
- `value`: `INT` / `TEXT` の内部型と、型付きの値を定義する。
- `engine`: CREATE / INSERT / SELECT / DELETE の実行と、永続DBの内部カタログの復元を担当する。
- `storage`: 8 KiBページ、INT / TEXTの行形式、relationファイルの読み書きを担当する。

DELETE は `DELETE FROM テーブル名 [WHERE 条件]` に対応する。WHERE は SELECT と同じ比較・AND / OR・括弧に対応し、条件に一致する行をすべて削除する。WHERE 省略時は全行削除する。テーブルと列定義は保持する。

SELECT の WHERE は比較演算子・AND / OR・括弧に対応する。永続DBの整数列 `id` に対する単独の等価条件では、構築済みのB+木で対象の行を探す。その他の条件には全件走査を使う。条件の文法と評価は [WHERE の仕様](docs/specs/where.md) に記載する。

CREATE の型名は実行器で内部型に変換し、SELECT は値と型を保持して返す。
INSERT は単一行・全列に対応し、列の定義順に型付きの値を保存する。
テーブル不在・列数不一致・型不一致は保存前にエラーを返す。暗黙の型変換は行わない。

`engine.OpenDatabase(path)` で永続DB、`NewDatabase()` でメモリDBを利用できる。永続DBでは正常に閉じて開き直した後も、CREATE・INSERT・DELETEの結果をSELECTで確認できる。

## 現在の設計と仕様

- [永続化の設計](docs/design/persistence.md) — ストレージの構成、SQL実行から保存までの流れ、採用理由と制約。
- [永続DBの保存形式](docs/specs/storage-format.md) — バイト配置、検証時点、書き込みとエラー時の保証。
- [WHEREの仕様](docs/specs/where.md) — 構文、条件評価、エラーの規則。

今後の作業は [TODO.md](TODO.md) で管理する。
