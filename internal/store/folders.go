package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Chat folders: each account groups its chats into folders in the chat
// sidebar. A chat is in at most one folder (chats.folder_id, '' for none).

const (
	maxFolders       = 200
	maxFolderNameLen = 80
)

var (
	ErrFolderNotFound  = errors.New("folder not found")
	errFolderNameTaken = errors.New("you already have a folder with that name")
	errTooManyFolders  = fmt.Errorf("you can have at most %d folders", maxFolders)
)

type Folder struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Sort      int    `json:"sort"`
	Chats     int    `json:"chats"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

type FolderPatch struct {
	Name *string `json:"name"`
	// Sort moves the folder to this position among its owner's folders
	// (0 = first); the others shift to make room.
	Sort *int `json:"sort"`
}

func cleanFolderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n == 0 || n > maxFolderNameLen {
		return "", fmt.Errorf("a folder name must be 1 to %d characters", maxFolderNameLen)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("a folder name must not contain control characters")
	}
	return name, nil
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// folderOf checks that folder id belongs to account owner; "" (no folder)
// always does.
func folderOf(q rowQuerier, id, owner string) error {
	if id == "" {
		return nil
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM folders WHERE id = ? AND user_id = ?`, id, owner).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrFolderNotFound
	}
	return nil
}

// nameTaken reports whether account owner has another folder called name,
// ignoring case.
func nameTaken(tx *sql.Tx, owner, name, except string) (bool, error) {
	rows, err := tx.Query(`SELECT name FROM folders WHERE user_id = ? AND id != ?`, owner, except)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
		if strings.EqualFold(n, name) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ListFolders returns account userID's folders in their order, each with how
// many chats it holds.
func (s *ChatStore) ListFolders(userID string) ([]Folder, error) {
	counts := map[string]int{}
	rows, err := s.Db.Query(`SELECT folder_id, COUNT(*) FROM chats WHERE user_id = ? AND folder_id != '' GROUP BY folder_id`, userID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		counts[id] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.Db.Query(`SELECT id, name, sort, created_at, updated_at FROM folders WHERE user_id = ? ORDER BY sort, created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Folder{}
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.Name, &f.Sort, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.Chats = counts[f.ID]
		out = append(out, f)
	}
	return out, rows.Err()
}

// CreateFolder adds a folder at the end of account userID's folders.
func (s *ChatStore) CreateFolder(userID, name string) (Folder, error) {
	name, err := cleanFolderName(name)
	if err != nil {
		return Folder{}, err
	}
	now := NowMs()
	f := Folder{ID: NewID(), Name: name, CreatedAt: now, UpdatedAt: now}
	err = s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(MAX(sort), -1) + 1 FROM folders WHERE user_id = ?`, userID).Scan(&n, &f.Sort); err != nil {
			return err
		}
		if n >= maxFolders {
			return errTooManyFolders
		}
		if taken, err := nameTaken(tx, userID, name, ""); err != nil || taken {
			if taken {
				err = errFolderNameTaken
			}
			return err
		}
		_, err := tx.Exec(`INSERT INTO folders (id, user_id, name, sort, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			f.ID, userID, f.Name, f.Sort, f.CreatedAt, f.UpdatedAt)
		return err
	})
	if err != nil {
		return Folder{}, err
	}
	return f, nil
}

// FolderOwner returns the account a folder belongs to.
func (s *ChatStore) FolderOwner(id string) (string, error) {
	var owner string
	err := s.Db.QueryRow(`SELECT user_id FROM folders WHERE id = ?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrFolderNotFound
	}
	return owner, err
}

// UpdateFolder renames a folder or moves it to another position.
func (s *ChatStore) UpdateFolder(id string, p FolderPatch) (Folder, error) {
	var name string
	if p.Name != nil {
		var err error
		if name, err = cleanFolderName(*p.Name); err != nil {
			return Folder{}, err
		}
	}
	var owner string
	err := s.tx(func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT user_id FROM folders WHERE id = ?`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFolderNotFound
		}
		if err != nil {
			return err
		}
		now := NowMs()
		if p.Name != nil {
			if taken, err := nameTaken(tx, owner, name, id); err != nil || taken {
				if taken {
					err = errFolderNameTaken
				}
				return err
			}
			if _, err := tx.Exec(`UPDATE folders SET name = ?, updated_at = ? WHERE id = ?`, name, now, id); err != nil {
				return err
			}
		}
		if p.Sort != nil {
			return moveFolder(tx, owner, id, *p.Sort, now)
		}
		return nil
	})
	if err != nil {
		return Folder{}, err
	}
	list, err := s.ListFolders(owner)
	if err != nil {
		return Folder{}, err
	}
	if i := slices.IndexFunc(list, func(f Folder) bool { return f.ID == id }); i >= 0 {
		return list[i], nil
	}
	return Folder{}, ErrFolderNotFound
}

// moveFolder puts folder id at position pos among owner's folders and
// numbers them all 0, 1, 2… in that order.
func moveFolder(tx *sql.Tx, owner, id string, pos int, now int64) error {
	rows, err := tx.Query(`SELECT id, sort FROM folders WHERE user_id = ? ORDER BY sort, created_at, id`, owner)
	if err != nil {
		return err
	}
	var ids []string
	sorts := map[string]int{}
	for rows.Next() {
		var fid string
		var sort int
		if err := rows.Scan(&fid, &sort); err != nil {
			rows.Close()
			return err
		}
		if fid != id {
			ids = append(ids, fid)
		}
		sorts[fid] = sort
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	pos = max(0, min(pos, len(ids)))
	ids = slices.Insert(ids, pos, id)
	for i, fid := range ids {
		if sorts[fid] == i {
			continue
		}
		if _, err := tx.Exec(`UPDATE folders SET sort = ?, updated_at = ? WHERE id = ?`, i, now, fid); err != nil {
			return err
		}
	}
	return nil
}

// FolderChatIDs lists the chats in a folder.
func (s *ChatStore) FolderChatIDs(id string) ([]string, error) {
	rows, err := s.Db.Query(`SELECT c.id FROM chats c JOIN folders f ON f.id = c.folder_id AND f.user_id = c.user_id WHERE f.id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		ids = append(ids, cid)
	}
	return ids, rows.Err()
}

// DeleteFolder removes a folder. Its chats go back to the top level, or with
// deleteChats are deleted with it. It returns how many chats it held.
func (s *ChatStore) DeleteFolder(id string, deleteChats bool) (int, error) {
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRow(`SELECT user_id FROM folders WHERE id = ?`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFolderNotFound
		}
		if err != nil {
			return err
		}
		q := `UPDATE chats SET folder_id = '' WHERE folder_id = ? AND user_id = ?`
		if deleteChats {
			q = `DELETE FROM chats WHERE folder_id = ? AND user_id = ?`
		}
		res, err := tx.Exec(q, id, owner)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.Exec(`DELETE FROM folders WHERE id = ?`, id)
		return err
	})
	return int(n), err
}

func FolderErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrFolderNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errFolderNameTaken), errors.Is(err, errTooManyFolders):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}
