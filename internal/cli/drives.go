package cli

import (
	"errors"
	"uuid"

	"github.com/spf13/cobra"
)

func newDrivesCommand() *cobra.Command {
	drives := &cobra.Command{
		Use: "drives", Short: "List and manage drives", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := NewAuthenticatedClient(cmd)
			if err != nil {
				return err
			}
			list, err := c.Drives(cmd.Context())
			if err != nil {
				return err
			}
			cmd.Printf("Default drive: %s\n", list.DefaultDriveID)
			for _, drive := range list.Drives {
				cmd.Printf("%s  %s  %s  %s\n", drive.ID, drive.Driver, drive.Status, drive.Name)
			}
			return nil
		},
	}
	var driver string
	create := &cobra.Command{
		Use: "create <name>", Short: "Create a drive and print its UUID", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := NewAuthenticatedClient(cmd)
			if err != nil {
				return err
			}
			drive, err := c.CreateDrive(cmd.Context(), args[0], driver)
			if err != nil {
				return err
			}
			cmd.Println(drive.ID)
			return nil
		},
	}
	create.Flags().StringVar(&driver, "driver", "", "storage engine (bbolt, badger, localstorage)")
	_ = create.MarkFlagRequired("driver")
	drives.AddCommand(create, newDriveRenameCommand(), newDriveDeleteCommand())
	return drives
}

func newDriveRenameCommand() *cobra.Command {
	return &cobra.Command{
		Use: "rename <id> <name>", Short: "Rename a drive by UUID", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := driveCommandID(args[0])
			if err != nil {
				return err
			}
			c, err := NewAuthenticatedClient(cmd)
			if err != nil {
				return err
			}
			drive, err := c.RenameDrive(cmd.Context(), id, args[1])
			if err != nil {
				return err
			}
			cmd.Printf("%s  %s\n", drive.ID, drive.Name)
			return nil
		},
	}
}

func newDriveDeleteCommand() *cobra.Command {
	var confirmed bool
	command := &cobra.Command{
		Use: "delete <id> --yes", Short: "Permanently delete a drive and its files", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !confirmed {
				return errors.New("deletion permanently removes the drive and all its files; pass --yes to confirm")
			}
			id, err := driveCommandID(args[0])
			if err != nil {
				return err
			}
			c, err := NewAuthenticatedClient(cmd)
			if err != nil {
				return err
			}
			return c.DeleteDrive(cmd.Context(), id)
		},
	}
	command.Flags().BoolVar(&confirmed, "yes", false, "confirm permanent deletion")
	return command
}

func driveCommandID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), errors.New("invalid drive UUID")
	}
	return id, nil
}
