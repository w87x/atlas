package agent

import (
	"context"
	"errors"
	"strings"
)

type ChatProjectInfo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Status        string `json:"status"`
	Hidden        bool   `json:"hidden"`
	Facts         int    `json:"facts"`
	AllFacts      int    `json:"all_facts"`
	SharedFacts   int    `json:"shared_facts"`
	ActiveChats   int    `json:"active_chats"`
	ArchivedChats int    `json:"archived_chats"`
}

// ChatProjects lists project banks with their chat and memory use. A hidden chat
// project still has the same memory status and remains available to recall.
func (e *Engine) ChatProjects(ctx context.Context) ([]ChatProjectInfo, error) {
	rows, err := e.DB.Query(ctx, `SELECT b.id,b.name,b.description,b.status,b.chat_hidden,
   (SELECT count(*) FROM memory_facts f WHERE f.bank_id=b.id AND f.valid_to IS NULL),
   (SELECT count(*) FROM memory_facts f WHERE f.bank_id=b.id),
   (SELECT count(*) FROM memory_fact_banks fb WHERE fb.bank_id=b.id),
   (SELECT count(*) FROM chats c WHERE c.project_bank_id=b.id AND NOT c.archived),
   (SELECT count(*) FROM chats c WHERE c.project_bank_id=b.id AND c.archived)
  FROM memory_banks b WHERE b.kind='project' ORDER BY lower(b.name),b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatProjectInfo{}
	for rows.Next() {
		var p ChatProjectInfo
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.Status, &p.Hidden, &p.Facts, &p.AllFacts, &p.SharedFacts, &p.ActiveChats, &p.ArchivedChats); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (e *Engine) SetChatProjectHidden(ctx context.Context, id int64, hidden bool) error {
	tag, err := e.DB.Exec(ctx, `UPDATE memory_banks SET chat_hidden=$2 WHERE id=$1 AND kind='project'`, id, hidden)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("project not found")
	}
	e.Emit("projects.update", nil)
	return nil
}
func (e *Engine) RenameChatProject(ctx context.Context, id int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("project name is required")
	}
	if len([]rune(name)) > 120 {
		return errors.New("project name is too long")
	}
	tag, err := e.DB.Exec(ctx, `UPDATE memory_banks SET name=$2 WHERE id=$1 AND kind='project'`, id, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("project not found")
	}
	e.Emit("projects.update", nil)
	e.Emit("chats.update", nil)
	return nil
}
func (e *Engine) CreateChatProject(ctx context.Context, name string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, errors.New("project name is required")
	}
	if len([]rune(name)) > 120 {
		return 0, errors.New("project name is too long")
	}
	var id int64
	err := e.DB.QueryRow(ctx, `INSERT INTO memory_banks(kind,name,owner) VALUES('project',$1,'') RETURNING id`, name).Scan(&id)
	if err != nil {
		return 0, err
	}
	e.Emit("projects.update", nil)
	return id, nil
}

// DeleteChatProject is explicitly destructive: the bank's facts and related memory
// are deleted by foreign-key cascades; linked chats are unassigned.
func (e *Engine) DeleteChatProject(ctx context.Context, id int64) error {
	rows, err := e.DB.Query(ctx, `SELECT topic FROM chats WHERE project_bank_id=$1`, id)
	if err != nil {
		return err
	}
	var topics []string
	for rows.Next() {
		var t string
		if err = rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		topics = append(topics, t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, topic := range topics {
		if e.ChatBusy(ChatKey("web", topic)) {
			return errors.New("a chat in this project is working; wait for it to finish before deleting the project")
		}
	}
	tag, err := e.DB.Exec(ctx, `DELETE FROM memory_banks WHERE id=$1 AND kind='project'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("project not found")
	}
	e.Emit("projects.update", nil)
	e.Emit("chats.update", nil)
	return nil
}

// HideUnusedChatProjects hides only projects with no active or archived chats.
// It does not change the project bank's memory status or remove any facts.
func (e *Engine) HideUnusedChatProjects(ctx context.Context) (int64, error) {
	tag, err := e.DB.Exec(ctx, `UPDATE memory_banks b SET chat_hidden=true WHERE b.kind='project' AND NOT b.chat_hidden AND NOT EXISTS (SELECT 1 FROM chats c WHERE c.project_bank_id=b.id)`)
	if err != nil {
		return 0, err
	}
	e.Emit("projects.update", nil)
	return tag.RowsAffected(), nil
}
