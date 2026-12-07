package pb_migrations

import (
	"strings"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"

	"github.com/wireops/wireops/internal/auth"
)

func init() {
	m.Register(func(app core.App) error {
		records, err := app.FindAllRecords("invites")
		if err != nil {
			return err
		}
		for _, record := range records {
			token := record.GetString("token")
			if strings.HasPrefix(token, auth.InviteTokenHashPrefix) {
				continue
			}
			record.Set("token", auth.HashInviteToken(token))
			if err := app.Save(record); err != nil {
				return err
			}
		}
		return nil
	}, nil)
}
