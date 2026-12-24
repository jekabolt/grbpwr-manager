package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

// checkTicket returns a single yes/no answer, never private content in the CI log.
func (c *client) checkTicket(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	invalid := errors.New("no active matching task")
	if !tickerRe.MatchString(key) {
		return invalid
	}
	id, err := c.resolveTask(ctx, key)
	if err != nil {
		return err
	}
	d, err := c.getTask(ctx, id)
	if err != nil {
		return err
	}
	t := sub(d, "task")
	if num(t, "id") != id || ticker(t) != strings.ToUpper(key) || str(t, "archivedAt") != "" {
		return invalid
	}
	switch statusName(str(t, "status")) {
	case "backlog", "todo", "in_progress", "review":
		return nil
	}
	return invalid
}
