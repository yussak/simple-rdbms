package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const controlName = "CONTROL"

var controlMagic = [8]byte{'S', 'R', 'D', 'B', 'M', 'S', '0', '1'}

// Store は1つのDBディレクトリを扱う。各操作でファイルを開き、更新後に同期する。
type Store struct {
	path          string
	closed        bool
	readPageCount uint64
}

func Open(path string) (*Store, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, fmt.Errorf("DBディレクトリを作れません: %w", err)
		}
		if err := os.Mkdir(filepath.Join(path, "relations"), 0700); err != nil {
			return nil, fmt.Errorf("relationsディレクトリを作れません: %w", err)
		}
		control := make([]byte, 16)
		copy(control[:8], controlMagic[:])
		binary.LittleEndian.PutUint32(control[8:12], 1)
		binary.LittleEndian.PutUint32(control[12:16], PageSize)
		f, err := os.OpenFile(filepath.Join(path, controlName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, fmt.Errorf("CONTROLを作れません: %w", err)
		}
		_, writeErr := f.Write(control)
		if writeErr == nil {
			writeErr = f.Sync()
		}
		closeErr := f.Close()
		if writeErr != nil {
			return nil, errors.Join(fmt.Errorf("CONTROLを書けません: %w", writeErr), closeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("CONTROLを閉じられません: %w", closeErr)
		}
		s := &Store{path: path}
		for _, id := range []int64{1, 2} {
			if err := s.CreateRelation(id); err != nil {
				return nil, err
			}
		}
		if err := syncDir(filepath.Join(path, "relations")); err != nil {
			return nil, err
		}
		if err := syncDir(path); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("DBディレクトリを確認できません: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("DBのパスはディレクトリではありません")
	}
	control, err := os.ReadFile(filepath.Join(path, controlName))
	if err != nil {
		return nil, fmt.Errorf("CONTROLを読めません: %w", err)
	}
	if len(control) != 16 || string(control[:8]) != string(controlMagic[:]) || binary.LittleEndian.Uint32(control[8:12]) != 1 || binary.LittleEndian.Uint32(control[12:16]) != PageSize {
		return nil, fmt.Errorf("CONTROLの形式またはバージョンが不正です")
	}
	return &Store{path: path}, nil
}

func (s *Store) relationPath(id int64) string {
	return filepath.Join(s.path, "relations", strconv.FormatInt(id, 10))
}

func (s *Store) checkOpen() error {
	if s.closed {
		return fmt.Errorf("DBは既に閉じています")
	}
	return nil
}

func (s *Store) CreateRelation(id int64) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if id < 1 {
		return fmt.Errorf("relation番号が不正です: %d", id)
	}
	f, err := os.OpenFile(s.relationPath(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("relation %d を作れません: %w", id, err)
	}
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("relation %d を同期できません: %w", id, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("relation %d を閉じられません: %w", id, err)
	}
	return syncDir(filepath.Join(s.path, "relations"))
}

func (s *Store) ReadAll(id int64) ([][]byte, error) {
	var rows [][]byte
	err := s.ScanRows(id, func(_ RowLocation, row []byte) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// RowLocation は1つのテーブルファイル内での行の位置を表す。
// ページ番号と、そのページ内の項目識別子の番号は0から数える。
type RowLocation struct {
	Page int64
	Slot int
}

// RelationEnd はファイルのページ数と末尾ページのヘッダーを記録する。
type RelationEnd struct {
	pageCount int64
	header    [headerSize]byte
}

// RelationEnd は行の追加を検出するための末尾情報を返す。
// 追加はページ数を増やすか、末尾ページの項目領域を伸ばす。
func (s *Store) RelationEnd(id int64) (RelationEnd, error) {
	var end RelationEnd
	err := s.withReadRelation(id, func(f *os.File, pageCount int64) error {
		end.pageCount = pageCount
		if pageCount == 0 {
			return nil
		}
		if _, err := f.ReadAt(end.header[:], (pageCount-1)*PageSize); err != nil {
			return fmt.Errorf("relation %d の末尾ページのヘッダーを読めません: %w", id, err)
		}
		return nil
	})
	return end, err
}

// ScanRows は物理順に読み、削除されていない行の位置と内容を渡す。
func (s *Store) ScanRows(id int64, visit func(RowLocation, []byte) error) error {
	return s.withReadRelation(id, func(f *os.File, pageCount int64) error {
		for number := range pageCount {
			page, err := s.readRelationPage(f, id, number)
			if err != nil {
				return err
			}
			for slot := range page.slotCount() {
				if page.slotDeleted(slot) {
					continue
				}
				if err := visit(RowLocation{Page: number, Slot: slot}, page.copyRow(slot)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ReadRowsAt は指定された位置の行を順番どおりに返す。
// 同じページが続く場合は1回だけ読み込む。
func (s *Store) ReadRowsAt(id int64, locations []RowLocation) ([][]byte, error) {
	var rows [][]byte
	err := s.withReadRelation(id, func(f *os.File, pageCount int64) error {
		var page *Page
		current := int64(-1)
		for _, location := range locations {
			if location.Page < 0 || location.Page >= pageCount {
				return fmt.Errorf("relation %d のページ番号 %d が範囲外です", id, location.Page)
			}
			if location.Page != current {
				var err error
				page, err = s.readRelationPage(f, id, location.Page)
				if err != nil {
					return err
				}
				current = location.Page
			}
			if location.Slot < 0 || location.Slot >= page.slotCount() {
				return fmt.Errorf("relation %d のページ %d に項目識別子 %d がありません", id, current, location.Slot)
			}
			if page.slotDeleted(location.Slot) {
				continue
			}
			rows = append(rows, page.copyRow(location.Slot))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// ReadPageCount は行の走査と位置指定読み出しで読み込んだページの累計を返す。
// ヘッダーのみの読み込みは含まない。OSのキャッシュを含み、物理ディスクへのアクセス回数とは異なる。
func (s *Store) ReadPageCount() uint64 {
	return s.readPageCount
}

func (s *Store) readRelationPage(f *os.File, id, number int64) (*Page, error) {
	var buf [PageSize]byte
	if _, err := f.ReadAt(buf[:], number*PageSize); err != nil {
		return nil, fmt.Errorf("relation %d のページ %d を読めません: %w", id, number, err)
	}
	s.readPageCount++
	page, err := ParsePage(buf[:])
	if err != nil {
		return nil, fmt.Errorf("relation %d のページ %d: %w", id, number, err)
	}
	return page, nil
}

func (s *Store) withReadRelation(id int64, read func(*os.File, int64) error) (retErr error) {
	if err := s.checkOpen(); err != nil {
		return err
	}
	f, err := os.Open(s.relationPath(id))
	if err != nil {
		return fmt.Errorf("relation %d を開けません: %w", id, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("relation %d を閉じられません: %w", id, err))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("relation %d を調べられません: %w", id, err)
	}
	if !info.Mode().IsRegular() || info.Size()%PageSize != 0 {
		return fmt.Errorf("relation %d のファイル形式が不正です", id)
	}
	return read(f, info.Size()/PageSize)
}

// ValidateRelation は行を読み込まず、ファイルの存在とページ長を確認する。
func (s *Store) ValidateRelation(id int64) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	info, err := os.Stat(s.relationPath(id))
	if err != nil {
		return fmt.Errorf("relation %d を調べられません: %w", id, err)
	}
	if !info.Mode().IsRegular() || info.Size()%PageSize != 0 {
		return fmt.Errorf("relation %d のファイル形式が不正です", id)
	}
	return nil
}

func (s *Store) Append(id int64, row []byte) (retErr error) {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if len(row) == 0 || len(row) > PageSize-headerSize-slotSize {
		return fmt.Errorf("行が1ページに収まりません: %d バイト", len(row))
	}
	f, err := os.OpenFile(s.relationPath(id), os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("relation %d を開けません: %w", id, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("relation %d を閉じられません: %w", id, err))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("relation %d を調べられません: %w", id, err)
	}
	if info.Size()%PageSize != 0 {
		return fmt.Errorf("relation %d のサイズがページ長の倍数ではありません", id)
	}
	offset := info.Size()
	page := NewPage()
	if offset > 0 {
		buf := make([]byte, PageSize)
		if _, err := f.ReadAt(buf, offset-PageSize); err != nil {
			return fmt.Errorf("relation %d の末尾ページを読めません: %w", id, err)
		}
		page, err = ParsePage(buf)
		if err != nil {
			return fmt.Errorf("relation %d の末尾ページが不正です: %w", id, err)
		}
		if page.CanAppend(len(row)) {
			offset -= PageSize
		} else {
			page = NewPage()
		}
	}
	if err := page.Append(row); err != nil {
		return err
	}
	if n, err := f.WriteAt(page.Bytes(), offset); err != nil {
		return fmt.Errorf("relation %d のページを書けません: %w", id, err)
	} else if n != PageSize {
		return fmt.Errorf("relation %d のページを最後まで書けません", id)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("relation %d を同期できません: %w", id, err)
	}
	return nil
}

// DeleteWhere は全ページの条件評価を終えてから、該当ページを書き戻す。
// 書き戻し途中のI/O失敗やクラッシュによる部分更新は、この段階では復旧しない。
func (s *Store) DeleteWhere(id int64, match func([]byte) (bool, error)) (deleted int, retErr error) {
	if err := s.checkOpen(); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(s.relationPath(id), os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("relation %d を開けません: %w", id, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("relation %d を閉じられません: %w", id, err))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("relation %d を調べられません: %w", id, err)
	}
	if info.Size()%PageSize != 0 {
		return 0, fmt.Errorf("relation %d のサイズがページ長の倍数ではありません", id)
	}
	type changedPage struct {
		offset int64
		page   *Page
	}
	var changed []changedPage
	for offset := int64(0); offset < info.Size(); offset += PageSize {
		buf := make([]byte, PageSize)
		if _, err := f.ReadAt(buf, offset); err != nil {
			return 0, fmt.Errorf("relation %d のページを読めません: %w", id, err)
		}
		page, err := ParsePage(buf)
		if err != nil {
			return 0, fmt.Errorf("relation %d のページ %d: %w", id, offset/PageSize, err)
		}
		count, err := page.MarkDeleted(match)
		if err != nil {
			return 0, fmt.Errorf("relation %d のページ %d: %w", id, offset/PageSize, err)
		}
		if count > 0 {
			deleted += count
			changed = append(changed, changedPage{offset: offset, page: page})
		}
	}
	for _, item := range changed {
		if n, err := f.WriteAt(item.page.Bytes(), item.offset); err != nil {
			return 0, fmt.Errorf("relation %d のページを書けません: %w", id, err)
		} else if n != PageSize {
			return 0, fmt.Errorf("relation %d のページを最後まで書けません", id)
		}
	}
	if len(changed) > 0 {
		if err := f.Sync(); err != nil {
			return 0, fmt.Errorf("relation %d を同期できません: %w", id, err)
		}
	}
	return deleted, nil
}

func (s *Store) Close() error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.closed = true
	return nil
}

func syncDir(path string) (retErr error) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("ディレクトリを開けません: %w", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("ディレクトリを閉じられません: %w", err))
		}
	}()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("ディレクトリを同期できません: %w", err)
	}
	return nil
}
