package check

import "github.com/trick77/ship/internal/uibuild"

func (r runner) cleanEmbed() error { return uibuild.CleanEmbed(r.root, r.c) }
