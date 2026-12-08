package infra

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

type PostgresService struct {
	container testcontainers.Container
	uri       string
	host      string
	port      int
}

func (p *PostgresService) URI() string  { return p.uri }
func (p *PostgresService) Host() string { return p.host }
func (p *PostgresService) Port() int    { return p.port }

func startPostgres(ctx context.Context, networkName string) (*PostgresService, error) {
	req := testcontainers.ContainerRequest{
		Image:        "postgres:14-alpine",
		ExposedPorts: []string{"5432/tcp"},
		Networks:     []string{networkName},
		NetworkAliases: map[string][]string{
			networkName: {"db"},
		},
		Env: map[string]string{
			"POSTGRES_USER":     pgUser,
			"POSTGRES_PASSWORD": pgPassword,
			"POSTGRES_DB":       pgDB,
		},
		WaitingFor: wait.ForListeningPort("5432/tcp").WithStartupTimeout(60 * time.Second),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("starting postgres: %w", err)
	}

	host, err := container.Host(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting postgres host: %w", err)
	}

	mappedPort, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return nil, fmt.Errorf("getting postgres port: %w", err)
	}

	port := mappedPort.Int()
	uri := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", pgUser, pgPassword, host, port, pgDB)

	return &PostgresService{
		container: container,
		uri:       uri,
		host:      host,
		port:      port,
	}, nil
}

// CanLogin reports whether the given role can log in to the database with a password.
func (p *PostgresService) CanLogin(ctx context.Context, username, password string) (bool, error) {
	// Connecting over TCP makes Postgres ask for the password, which a socket connection doesn't.
	uri := fmt.Sprintf("postgresql://%s:%s@localhost:5432/%s", username, password, pgDB)
	exitCode, _, err := p.container.Exec(ctx, []string{"psql", uri, "-tAc", "SELECT 1"})
	if err != nil {
		return false, fmt.Errorf("running psql: %w", err)
	}
	return exitCode == 0, nil
}

// RoleExists reports whether a role with the given name exists.
func (p *PostgresService) RoleExists(ctx context.Context, username string) (bool, error) {
	query := fmt.Sprintf("SELECT count(*) FROM pg_roles WHERE rolname = '%s'", username)
	exitCode, reader, err := p.container.Exec(ctx, []string{"psql", "-U", pgUser, "-d", pgDB, "-tAc", query})
	if err != nil {
		return false, fmt.Errorf("running psql: %w", err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		return false, fmt.Errorf("reading psql output: %w", err)
	}
	if exitCode != 0 {
		return false, fmt.Errorf("psql exited with %d: %s", exitCode, output)
	}
	// The output of Exec carries stream framing bytes before the text.
	return strings.HasSuffix(strings.TrimSpace(string(output)), "1"), nil
}
