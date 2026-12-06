package server

import (
	"context"

	"atlas/internal/todo"
)

// registerTodos exposes the one call a UI surface of the step list drives:
// todos.list, the open items by default, all=true with the finished ones
// included. It is a pure read over the service the agent tools
// (todo.RegisterTools) write through — todo_add, todo_complete, todo_remove.
// a.Ext.Todo is that same service; a local handle over the same tables is
// the fallback while extensions are not wired yet.
func (s *Server) registerTodos() {
	a := s.App
	svc := func() *todo.Service {
		if a.Ext.Todo != nil {
			return a.Ext.Todo
		}
		return todo.New(a.DB.Pool)
	}

	rpc(s, "todos.list", func(ctx context.Context, r struct {
		All bool `json:"all"`
	}) ([]todo.Todo, error) {
		return svc().List(ctx, r.All)
	})
}
