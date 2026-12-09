package cli

import (
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/owainlewis/machinist/internal/tickets"
	"github.com/spf13/cobra"
)

func newUserCommand(options *commandOptions) *cobra.Command {
	root := &cobra.Command{Use: "user", Short: "Manage team members"}

	var addRole string
	addCmd := &cobra.Command{
		Use:   "add <email>",
		Short: "Add a team member by email so they can sign in with Google",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			store, err := openTokenStore(options)
			if err != nil {
				return err
			}
			defer store.Close()
			user, err := store.AddUserByEmail(command.Context(), args[0], strings.TrimSpace(addRole), "cli")
			if errors.Is(err, tickets.ErrInviteConflict) {
				return errors.New("a user with that email already exists")
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(options.stdout, "added %s (%s) as %s\n", user.Email, user.ID, user.Role)
			return nil
		},
	}
	addCmd.Flags().StringVar(&addRole, "role", tickets.UserRoleMember, "role for the user: admin, member, or viewer")
	root.AddCommand(addCmd)

	root.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List team members",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			store, err := openTokenStore(options)
			if err != nil {
				return err
			}
			defer store.Close()
			users, err := store.ListUsers(command.Context())
			if err != nil {
				return err
			}
			table := tabwriter.NewWriter(options.stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(table, "ID\tGITHUB\tNAME\tEMAIL\tROLE\tSTATUS\tLAST SEEN\tCREATED")
			for _, u := range users {
				status := "active"
				if u.DisabledAt != nil {
					status = "disabled"
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					u.ID, dashIfEmpty(u.GitHubLogin), dashIfEmpty(u.Name), dashIfEmpty(u.Email), u.Role, status, displayTime(u.LastSeenAt), u.CreatedAt.Format(time.RFC3339))
			}
			return table.Flush()
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "set-role <id-login-or-email> <role>",
		Short: "Change a team member's role (admin, member, or viewer)",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			role := strings.TrimSpace(args[1])
			if !tickets.ValidUserRole(role) {
				return fmt.Errorf("invalid role %q; must be admin, member, or viewer", role)
			}
			store, err := openTokenStore(options)
			if err != nil {
				return err
			}
			defer store.Close()
			user, err := store.FindUserByIDOrLogin(command.Context(), args[0])
			if errors.Is(err, tickets.ErrNotFound) {
				return fmt.Errorf("no user matching %q", args[0])
			}
			if err != nil {
				return err
			}
			updated, err := store.UpdateUser(command.Context(), user.ID, &role, nil)
			if err != nil {
				return err
			}
			fmt.Fprintf(options.stdout, "updated %s (%s) role to %s\n", displayUserLabel(updated), updated.ID, updated.Role)
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "disable <id-login-or-email>",
		Short: "Disable a team member and revoke all their sessions",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			store, err := openTokenStore(options)
			if err != nil {
				return err
			}
			defer store.Close()
			user, err := store.FindUserByIDOrLogin(command.Context(), args[0])
			if errors.Is(err, tickets.ErrNotFound) {
				return fmt.Errorf("no user matching %q", args[0])
			}
			if err != nil {
				return err
			}
			dis := true
			updated, err := store.UpdateUser(command.Context(), user.ID, nil, &dis)
			if err != nil {
				return err
			}
			fmt.Fprintf(options.stdout, "disabled %s (%s)\n", displayUserLabel(updated), updated.ID)
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "enable <id-login-or-email>",
		Short: "Re-enable a disabled team member",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			store, err := openTokenStore(options)
			if err != nil {
				return err
			}
			defer store.Close()
			user, err := store.FindUserByIDOrLogin(command.Context(), args[0])
			if errors.Is(err, tickets.ErrNotFound) {
				return fmt.Errorf("no user matching %q", args[0])
			}
			if err != nil {
				return err
			}
			dis := false
			updated, err := store.UpdateUser(command.Context(), user.ID, nil, &dis)
			if err != nil {
				return err
			}
			fmt.Fprintf(options.stdout, "enabled %s (%s)\n", displayUserLabel(updated), updated.ID)
			return nil
		},
	})

	return root
}

func displayUserLabel(u tickets.User) string {
	if u.GitHubLogin != "" {
		return u.GitHubLogin
	}
	if u.Email != "" {
		return u.Email
	}
	return u.ID
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
