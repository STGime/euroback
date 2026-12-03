package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// ProjectsCmd returns the parent "projects" command.
func ProjectsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "projects",
		Aliases: []string{"project"},
		Short:   "Manage Eurobase projects",
	}
	cmd.AddCommand(projectsListCmd())
	cmd.AddCommand(projectsCreateCmd())
	cmd.AddCommand(projectsDeleteCmd())
	// "eurobase switch" is the command; "projects switch" is where people
	// look for it.
	cmd.AddCommand(SwitchCmd())
	return cmd
}

func projectsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all projects",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := NewClientFromConfig()
			if err != nil {
				return err
			}

			data, err := client.Get("/v1/tenants")
			if err != nil {
				return err
			}

			var projects []struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				Slug   string `json:"slug"`
				Plan   string `json:"plan"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal(data, &projects); err != nil {
				return fmt.Errorf("parsing response: %w", err)
			}

			jsonOut, _ := cmd.Flags().GetBool("json")
			if jsonOut {
				PrintJSON(projects)
				return nil
			}

			cfg, _ := LoadConfig()
			headers := []string{"ID", "Name", "Slug", "Plan", "Status"}
			var rows [][]string
			for _, p := range projects {
				marker := ""
				if cfg != nil && p.ID == cfg.ActiveProject {
					marker = " *"
				}
				rows = append(rows, []string{p.ID, p.Name + marker, p.Slug, p.Plan, p.Status})
			}
			PrintTable(headers, rows)
			return nil
		},
	}
}

func projectsCreateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := NewClientFromConfig()
			if err != nil {
				return err
			}

			name := args[0]
			slug := strings.ToLower(strings.ReplaceAll(name, " ", "-"))

			body := map[string]string{
				"name": name,
				"slug": slug,
			}
			data, err := client.Post("/v1/tenants", body)
			if err != nil {
				return err
			}

			var project struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Slug string `json:"slug"`
			}
			if err := json.Unmarshal(data, &project); err != nil {
				return fmt.Errorf("parsing response: %w", err)
			}

			PrintSuccess(fmt.Sprintf("Created project: %s (%s)", project.Name, project.Slug))
			fmt.Printf("  ID: %s\n", project.ID)
			return nil
		},
	}
}

func projectsDeleteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete <slug-or-id>",
		Short: "Delete a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			confirm, _ := cmd.Flags().GetBool("confirm")
			if !confirm {
				PrintError("This will permanently delete the project and all its data.")
				fmt.Println("  Re-run with --confirm to proceed.")
				return nil
			}

			client, err := NewClientFromConfig()
			if err != nil {
				return err
			}

			// Accept the slug as well as the id, like "switch"; the API
			// takes the id. An id is used as given (as before), so a
			// project the listing doesn't show can still be deleted by id.
			id := args[0]
			if _, perr := uuid.Parse(id); perr != nil || len(id) != 36 {
				p, err := findProject(client, id)
				if err != nil {
					return err
				}
				id = p.ID
			}

			_, err = client.Delete("/v1/tenants/" + id)
			if err != nil {
				return err
			}

			// Clear active project if it was deleted
			cfg, _ := LoadConfig()
			if cfg != nil && cfg.ActiveProject == id {
				cfg.ActiveProject = ""
				cfg.ProjectSlug = ""
				_ = SaveConfig(cfg)
			}

			PrintSuccess("Project deleted")
			return nil
		},
	}
	cmd.Flags().Bool("confirm", false, "Confirm deletion")
	return cmd
}

// SwitchCmd returns the "switch" command for changing the active project.
func SwitchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "switch <slug-or-id>",
		Short: "Switch active project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := NewClientFromConfig()
			if err != nil {
				return err
			}

			p, err := findProject(client, args[0])
			if err != nil {
				return err
			}
			cfg, err := LoadConfig()
			if err != nil {
				return err
			}
			cfg.ActiveProject = p.ID
			cfg.ProjectSlug = p.Slug
			if err := SaveConfig(cfg); err != nil {
				return err
			}
			PrintSuccess(fmt.Sprintf("Switched to project: %s (%s)", p.Name, p.Slug))
			return nil
		},
	}
}

type projectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

// findProject looks a project up by id or slug among the caller's projects.
func findProject(client *APIClient, target string) (projectRef, error) {
	data, err := client.Get("/v1/tenants")
	if err != nil {
		return projectRef{}, err
	}
	var projects []projectRef
	if err := json.Unmarshal(data, &projects); err != nil {
		return projectRef{}, fmt.Errorf("parsing response: %w", err)
	}
	return matchProject(projects, target)
}

func matchProject(projects []projectRef, target string) (projectRef, error) {
	for _, p := range projects {
		if p.ID == target || p.Slug == target {
			return p, nil
		}
	}
	return projectRef{}, fmt.Errorf("project %q not found", target)
}
