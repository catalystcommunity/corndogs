package postgresstore

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPurgeArchivedTasks(t *testing.T) {
	if os.Getenv("DATABASE_HOST") == "" {
		t.Skip("set DATABASE_HOST to test PostgreSQL")
	}
	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s", DatabaseHost, DatabaseUser, DatabasePassword, DatabaseName, DatabasePort, DatabaseSSLMode)
	db, err := gorm.Open(postgres.Open(dsn))
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	defer conn.Close()
	old := DB
	defer func() { DB = old }()
	DB = db.Begin()
	require.NoError(t, DB.Error)
	defer DB.Rollback()
	require.NoError(t, DB.Exec("CREATE TEMP TABLE archived_tasks (uuid uuid PRIMARY KEY, update_time bigint)").Error)
	require.NoError(t, DB.Exec("INSERT INTO archived_tasks SELECT gen_random_uuid(), i FROM generate_series(1,3) i").Error)
	s := PostgresStore{}
	for _, want := range []int{1, 1, 0} {
		n, err := s.PurgeArchivedTasks(context.Background(), 2, 1)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	var remaining []int64
	require.NoError(t, DB.Raw("SELECT update_time FROM archived_tasks").Scan(&remaining).Error)
	require.Equal(t, []int64{3}, remaining)
}
