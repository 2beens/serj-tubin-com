package exercises

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/2beens/serjtubincom/internal/telemetry/tracing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
)

var ErrExerciseNotFound = errors.New("exercise not found")

type ExerciseParams struct {
	ExerciseID         string   // single ID (backward compat)
	ExerciseIDs        []string // multi-select; used when non-empty
	MuscleGroup        string
	From               *time.Time
	To                 *time.Time
	OnlyProd           bool
	ExcludeTestingData bool
}

type ListParams struct {
	ExerciseParams
	Page int
	Size int
}

type Repo struct {
	db *pgxpool.Pool
}

func NewRepo(db *pgxpool.Pool) *Repo {
	return &Repo{
		db: db,
	}
}

func (r *Repo) Add(ctx context.Context, exercise Exercise) (_ *Exercise, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.add")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()

	metadataJSON, err := json.Marshal(exercise.Metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal metadata: %w", err)
	}

	var idempotencyKey any
	if exercise.IdempotencyKey != "" {
		idempotencyKey = exercise.IdempotencyKey
	}

	// A repeat with the same key returns the row already stored. NULL keys are not unique.
	var (
		id            int
		exerciseID    string
		muscleGroup   string
		kilos         int
		reps          int
		metadataBytes []byte
		createdAt     time.Time
	)
	err = r.db.QueryRow(
		ctx,
		`WITH ins AS (
			INSERT INTO exercise
				(exercise_id, muscle_group, kilos, reps, metadata, created_at, idempotency_key)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (idempotency_key) DO NOTHING
			RETURNING id, exercise_id, muscle_group, kilos, reps, metadata, created_at
		)
		SELECT id, exercise_id, muscle_group, kilos, reps, metadata, created_at FROM ins
		UNION ALL
		SELECT id, exercise_id, muscle_group, kilos, reps, metadata, created_at
		FROM exercise
		WHERE idempotency_key = $7
			AND NOT EXISTS (SELECT 1 FROM ins)`,
		exercise.ExerciseID,
		exercise.MuscleGroup,
		exercise.Kilos,
		exercise.Reps,
		metadataJSON,
		exercise.CreatedAt,
		idempotencyKey,
	).Scan(&id, &exerciseID, &muscleGroup, &kilos, &reps, &metadataBytes, &createdAt)
	if err != nil {
		return nil, err
	}

	metadata, err := metadataToStrings(metadataBytes, id)
	if err != nil {
		return nil, err
	}

	span.SetAttributes(attribute.Int("exercise.id", id))

	return &Exercise{
		ID:             id,
		ExerciseID:     exerciseID,
		MuscleGroup:    muscleGroup,
		Kilos:          kilos,
		Reps:           reps,
		CreatedAt:      createdAt,
		Metadata:       metadata,
		IdempotencyKey: exercise.IdempotencyKey,
	}, nil
}

func (r *Repo) Update(ctx context.Context, exercise *Exercise) (err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.update")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.Int("id", exercise.ID))

	tag, err := r.db.Exec(
		ctx,
		`UPDATE exercise SET exercise_id = $1, muscle_group = $2, kilos = $3, reps = $4, metadata = $5, created_at = $6 WHERE id = $7;`,
		exercise.ExerciseID, exercise.MuscleGroup, exercise.Kilos, exercise.Reps, exercise.Metadata, exercise.CreatedAt, exercise.ID,
	)
	if err != nil {
		return err
	}

	if tag.RowsAffected() == 0 {
		return ErrExerciseNotFound
	}

	return nil
}

func (r *Repo) Delete(ctx context.Context, id int) (err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.delete")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.Int("id", id))

	tag, err := r.db.Exec(
		ctx,
		`DELETE FROM exercise WHERE id = $1`,
		id,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrExerciseNotFound
	}
	return nil
}

func (r *Repo) Get(ctx context.Context, id int) (_ *Exercise, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.get")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.Int("id", id))

	rows, err := r.db.Query(
		ctx,
		`
			SELECT
				e.id, e.exercise_id, COALESCE(et.name, e.exercise_id) as name, e.muscle_group, e.kilos, e.reps, e.metadata, e.created_at
			FROM exercise e
			LEFT JOIN exercise_type et ON e.exercise_id = et.exercise_id AND e.muscle_group = et.muscle_group
			WHERE id = $1;`,
		id,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	if err := rows.Err(); err != nil {
		return nil, err
	}

	exercises, err := r.rows2exercises(rows)
	if err != nil {
		return nil, err
	}

	if len(exercises) != 1 {
		return nil, ErrExerciseNotFound
	}

	return &exercises[0], nil
}

// effectiveExerciseIDs returns the exercise IDs to filter by (nil = no filter).
func (params ExerciseParams) effectiveExerciseIDs() []string {
	if len(params.ExerciseIDs) > 0 {
		return params.ExerciseIDs
	}
	if params.ExerciseID != "" {
		return []string{params.ExerciseID}
	}
	return nil
}

// ListAll returns all exercises for a certain muscle group and optional exercise ID(s).
func (r *Repo) ListAll(ctx context.Context, params ExerciseParams) (_ []Exercise, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.listall")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.String("muscle_group", params.MuscleGroup))
	span.SetAttributes(attribute.Bool("only-prod", params.OnlyProd))
	span.SetAttributes(attribute.Bool("exclude-testing-data", params.ExcludeTestingData))
	if params.From != nil {
		span.SetAttributes(attribute.String("from", params.From.String()))
	}
	if params.To != nil {
		span.SetAttributes(attribute.String("to", params.To.String()))
	}

	ids := params.effectiveExerciseIDs()
	var whereParts []string
	var args []interface{}
	argIndex := 1

	if len(ids) == 1 {
		whereParts = append(whereParts, fmt.Sprintf("e.exercise_id = $%d", argIndex))
		args = append(args, ids[0])
		argIndex++
	} else if len(ids) > 1 {
		placeholders := make([]string, len(ids))
		for i := range ids {
			placeholders[i] = fmt.Sprintf("$%d", argIndex)
			args = append(args, ids[i])
			argIndex++
		}
		whereParts = append(whereParts, "e.exercise_id IN ("+strings.Join(placeholders, ",")+")")
	}

	// Only filter by muscle_group when a specific group is selected (not "all")
	if params.MuscleGroup != "" && params.MuscleGroup != "all" {
		whereParts = append(whereParts, fmt.Sprintf("e.muscle_group = $%d", argIndex))
		args = append(args, params.MuscleGroup)
		argIndex++
	}
	whereParts = append(whereParts, fmt.Sprintf("($%d::timestamp IS NULL OR e.created_at >= $%d)", argIndex, argIndex))
	args = append(args, params.From)
	argIndex++
	whereParts = append(whereParts, fmt.Sprintf("($%d::timestamp IS NULL OR e.created_at < $%d)", argIndex, argIndex))
	args = append(args, params.To)
	argIndex++
	whereParts = append(whereParts, fmt.Sprintf("($%d::boolean IS FALSE OR e.metadata->>'env' = 'prod' OR e.metadata->>'env' = 'production')", argIndex))
	args = append(args, params.OnlyProd)
	argIndex++
	whereParts = append(whereParts, fmt.Sprintf("($%d::boolean IS FALSE OR (COALESCE(e.metadata->>'testing', '') <> 'true' AND COALESCE(e.metadata->>'test', '') <> 'true'))", argIndex))
	args = append(args, params.ExcludeTestingData)

	whereClause := "WHERE " + strings.Join(whereParts, " AND ")
	query := `
			SELECT
				e.id, e.exercise_id, COALESCE(et.name, e.exercise_id) as name, e.muscle_group, e.kilos, e.reps, e.metadata, e.created_at
			FROM exercise e
			LEFT JOIN exercise_type et ON e.exercise_id = et.exercise_id AND e.muscle_group = et.muscle_group
				` + whereClause + `
			ORDER BY e.created_at DESC;`

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}

	exercises, err := r.rows2exercises(rows)
	if err != nil {
		return nil, fmt.Errorf("rows2exercises: %w", err)
	}
	return exercises, nil
}

// List is like ListAll, but it returns the specific PAGE for a certain muscle group and exercise ID
// i.e. is used for pagination.
func (r *Repo) List(ctx context.Context, params ListParams) (_ []Exercise, total int, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.list")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.Int("page", params.Page))
	span.SetAttributes(attribute.Int("size", params.Size))
	span.SetAttributes(attribute.String("exercise_id", params.ExerciseID))
	span.SetAttributes(attribute.String("muscle_group", params.MuscleGroup))
	span.SetAttributes(attribute.Bool("only-prod", params.OnlyProd))
	span.SetAttributes(attribute.Bool("exclude-testing-data", params.ExcludeTestingData))
	if params.From != nil {
		span.SetAttributes(attribute.String("from", params.From.String()))
	}
	if params.To != nil {
		span.SetAttributes(attribute.String("to", params.To.String()))
	}

	if params.Page < 1 {
		return nil, -1, errors.New("page must be greater than 0")
	}
	if params.Size < 1 {
		return nil, -1, errors.New("size must be greater than 0")
	}

	limit := params.Size
	offset := (params.Page - 1) * params.Size
	countAll, err := r.ExercisesCount(ctx, params)
	if err != nil {
		return nil, -1, err
	}

	span.SetAttributes(attribute.Int("count_all", countAll))
	span.SetAttributes(attribute.Int("limit", limit))
	span.SetAttributes(attribute.Int("offset", offset))

	rows, err := r.db.Query(
		ctx,
		`
			SELECT
				e.id, e.exercise_id, COALESCE(et.name, e.exercise_id) as name, e.muscle_group, e.kilos, e.reps, e.metadata, e.created_at
			FROM exercise e
			LEFT JOIN exercise_type et ON e.exercise_id = et.exercise_id AND e.muscle_group = et.muscle_group
				WHERE ($1::text = '' OR e.exercise_id = $1)
				AND ($2::text = '' OR e.muscle_group = $2)
				AND ($3::timestamp IS NULL OR e.created_at >= $3)
				AND ($4::timestamp IS NULL OR e.created_at < $4)
				AND ($5::boolean IS FALSE OR e.metadata->>'env' = 'prod' OR e.metadata->>'env' = 'production')
				AND ($6::boolean IS FALSE OR (
					COALESCE(e.metadata->>'testing', '') <> 'true'
					AND COALESCE(e.metadata->>'test', '') <> 'true'
				))
			ORDER BY e.created_at DESC
			LIMIT $7
			OFFSET $8;`,
		params.ExerciseID, params.MuscleGroup,
		params.From, params.To,
		params.OnlyProd, params.ExcludeTestingData,
		limit, offset,
	)
	if err != nil {
		return nil, -1, err
	}
	defer rows.Close()

	if err := rows.Err(); err != nil {
		return nil, -1, err
	}

	exercises, err := r.rows2exercises(rows)
	if err != nil {
		return nil, -1, err
	}
	return exercises, countAll, nil
}

func (r *Repo) ExercisesCount(ctx context.Context, params ListParams) (_ int, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.count")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()

	rows, err := r.db.Query(ctx, `
		SELECT COUNT(*) FROM exercise
			WHERE ($1::text = '' OR exercise_id = $1)
			AND ($2::text = '' OR muscle_group = $2)
		  	AND ($3::timestamp IS NULL OR created_at >= $3)
			AND ($4::timestamp IS NULL OR created_at < $4)
			AND ($5::boolean IS FALSE OR metadata->>'env' = 'prod' OR metadata->>'env' = 'production')
			AND ($6::boolean IS FALSE OR (
				COALESCE(metadata->>'testing', '') <> 'true'
				AND COALESCE(metadata->>'test', '') <> 'true'
			));
	`,
		params.ExerciseID, params.MuscleGroup,
		params.From, params.To,
		params.OnlyProd, params.ExcludeTestingData,
	)
	if err != nil {
		return -1, err
	}
	defer rows.Close()

	if err := rows.Err(); err != nil {
		return -1, err
	}

	if rows.Next() {
		var count int
		if err := rows.Scan(&count); err == nil {
			return count, nil
		}
	}

	return -1, errors.New("unexpected error, failed to get exercises count")
}

func (r *Repo) rows2exercises(rows pgx.Rows) ([]Exercise, error) {
	var exercises []Exercise
	for rows.Next() {
		var id int
		var exerciseID string
		var exerciseName string
		var muscleGroup string
		var kilos int
		var reps int
		var metadataBytes []byte
		var createdAt time.Time
		if err := rows.Scan(&id, &exerciseID, &exerciseName, &muscleGroup, &kilos, &reps, &metadataBytes, &createdAt); err != nil {
			return nil, err
		}

		e := Exercise{
			ID:           id,
			ExerciseID:   exerciseID,
			ExerciseName: exerciseName,
			MuscleGroup:  muscleGroup,
			Kilos:        kilos,
			Reps:         reps,
			CreatedAt:    createdAt,
		}

		metadata, err := metadataToStrings(metadataBytes, id)
		if err != nil {
			return nil, err
		}
		e.Metadata = metadata

		exercises = append(exercises, e)
	}

	if exercises == nil {
		exercises = make([]Exercise, 0)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return exercises, nil
}

func metadataToStrings(metadataBytes []byte, exerciseID int) (map[string]string, error) {
	if len(metadataBytes) == 0 {
		return map[string]string{}, nil
	}

	var metadataMap map[string]any
	if err := json.Unmarshal(metadataBytes, &metadataMap); err != nil {
		return nil, fmt.Errorf("unmarshal metadata for exercise %d: %w", exerciseID, err)
	}

	metadata := make(map[string]string, len(metadataMap))
	for k, v := range metadataMap {
		if v == nil {
			continue
		}
		switch val := v.(type) {
		case string:
			metadata[k] = val
		default:
			metadata[k] = fmt.Sprint(val)
		}
	}
	return metadata, nil
}

// GetProgressOverTime returns progress statistics grouped by date for a muscle group.
// exerciseIDs is optional - when non-empty, filters to those exercise types.
func (r *Repo) GetProgressOverTime(ctx context.Context, muscleGroup string, exerciseIDs []string) (_ []ProgressData, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.progress_over_time")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.String("muscle_group", muscleGroup))
	if len(exerciseIDs) > 0 {
		span.SetAttributes(attribute.StringSlice("exercise_ids", exerciseIDs))
	}

	var query string
	var args []interface{}

	// Build WHERE conditions
	whereConditions := []string{
		"(metadata->>'env' = 'prod' OR metadata->>'env' = 'production')",
		"(metadata->>'testing' IS NULL OR metadata->>'testing' != 'true')",
		"(metadata->>'test' IS NULL OR metadata->>'test' != 'true')",
	}
	argIndex := 1

	if muscleGroup != "all" {
		whereConditions = append(whereConditions, fmt.Sprintf("muscle_group = $%d", argIndex))
		args = append(args, muscleGroup)
		argIndex++
	}

	if len(exerciseIDs) == 1 {
		whereConditions = append(whereConditions, fmt.Sprintf("exercise_id = $%d", argIndex))
		args = append(args, exerciseIDs[0])
		argIndex++
	} else if len(exerciseIDs) > 1 {
		placeholders := make([]string, len(exerciseIDs))
		for i := range exerciseIDs {
			placeholders[i] = fmt.Sprintf("$%d", argIndex)
			args = append(args, exerciseIDs[i])
			argIndex++
		}
		whereConditions = append(whereConditions, "exercise_id IN ("+strings.Join(placeholders, ",")+")")
	}

	whereClause := ""
	if len(whereConditions) > 0 {
		whereClause = "WHERE " + strings.Join(whereConditions, " AND ")
	}

	groupByExercise := len(exerciseIDs) > 1

	if groupByExercise {
		query = fmt.Sprintf(`
			SELECT 
				DATE(created_at)::text as date,
				exercise_id,
				AVG(kilos)::numeric(10,2) as avg_weight,
				MAX(kilos) as max_weight,
				SUM(kilos * reps)::numeric(10,2) as total_volume,
				COUNT(*) as exercise_count
			FROM exercise
			%s
			GROUP BY DATE(created_at), exercise_id
			HAVING COUNT(*) > 0 AND SUM(kilos * reps) > 0
			ORDER BY DATE(created_at) DESC, exercise_id
			LIMIT 500;
		`, whereClause)
	} else {
		query = fmt.Sprintf(`
			SELECT 
				DATE(created_at)::text as date,
				AVG(kilos)::numeric(10,2) as avg_weight,
				MAX(kilos) as max_weight,
				SUM(kilos * reps)::numeric(10,2) as total_volume,
				COUNT(*) as exercise_count
			FROM exercise
			%s
			GROUP BY DATE(created_at)
			HAVING COUNT(*) > 0 AND SUM(kilos * reps) > 0
			ORDER BY DATE(created_at) DESC
			LIMIT 90;
		`, whereClause)
	}

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query progress: %w", err)
	}
	defer rows.Close()

	var progress []ProgressData
	for rows.Next() {
		var pd ProgressData
		var dateStr string
		var avgWeight float64
		var maxWeight int
		var totalVolume float64
		var exerciseCount int

		if groupByExercise {
			var exerciseID string
			if err := rows.Scan(&dateStr, &exerciseID, &avgWeight, &maxWeight, &totalVolume, &exerciseCount); err != nil {
				return nil, fmt.Errorf("scan progress row: %w", err)
			}
			pd.ExerciseID = exerciseID
		} else {
			if err := rows.Scan(&dateStr, &avgWeight, &maxWeight, &totalVolume, &exerciseCount); err != nil {
				return nil, fmt.Errorf("scan progress row: %w", err)
			}
		}

		// Parse date
		date, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			return nil, fmt.Errorf("parse date %s: %w", dateStr, err)
		}

		pd.Date = date
		pd.AvgWeight = avgWeight
		pd.MaxWeight = maxWeight
		pd.TotalVolume = totalVolume
		pd.ExerciseCount = exerciseCount

		progress = append(progress, pd)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	// Reverse to get chronological order (oldest first)
	for i, j := 0, len(progress)-1; i < j; i, j = i+1, j-1 {
		progress[i], progress[j] = progress[j], progress[i]
	}

	if progress == nil {
		progress = make([]ProgressData, 0)
	}

	return progress, nil
}

// GetProgressOverTimeForPeriod returns progress statistics for the last N days.
// Same as GetProgressOverTime but restricted to created_at >= (CURRENT_DATE - days).
func (r *Repo) GetProgressOverTimeForPeriod(ctx context.Context, muscleGroup string, exerciseIDs []string, days int) (_ []ProgressData, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.progress_over_time_for_period")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.String("muscle_group", muscleGroup), attribute.Int("days", days))
	if len(exerciseIDs) > 0 {
		span.SetAttributes(attribute.StringSlice("exercise_ids", exerciseIDs))
	}

	var query string
	var args []any

	whereConditions := []string{
		"(metadata->>'env' = 'prod' OR metadata->>'env' = 'production')",
		"(metadata->>'testing' IS NULL OR metadata->>'testing' != 'true')",
		"(metadata->>'test' IS NULL OR metadata->>'test' != 'true')",
		"created_at >= CURRENT_DATE - ($1::integer * INTERVAL '1 day')",
	}
	args = append(args, days)
	argIndex := 2

	if muscleGroup != "all" {
		whereConditions = append(whereConditions, fmt.Sprintf("muscle_group = $%d", argIndex))
		args = append(args, muscleGroup)
		argIndex++
	}

	if len(exerciseIDs) == 1 {
		whereConditions = append(whereConditions, fmt.Sprintf("exercise_id = $%d", argIndex))
		args = append(args, exerciseIDs[0])
		argIndex++
	} else if len(exerciseIDs) > 1 {
		placeholders := make([]string, len(exerciseIDs))
		for i := range exerciseIDs {
			placeholders[i] = fmt.Sprintf("$%d", argIndex)
			args = append(args, exerciseIDs[i])
			argIndex++
		}
		whereConditions = append(whereConditions, "exercise_id IN ("+strings.Join(placeholders, ",")+")")
	}

	whereClause := "WHERE " + strings.Join(whereConditions, " AND ")
	limit := min(days+50, 400)
	groupByExercise := len(exerciseIDs) > 1

	if groupByExercise {
		query = fmt.Sprintf(`
			SELECT 
				DATE(created_at)::text as date,
				exercise_id,
				AVG(kilos)::numeric(10,2) as avg_weight,
				MAX(kilos) as max_weight,
				SUM(kilos * reps)::numeric(10,2) as total_volume,
				COUNT(*) as exercise_count
			FROM exercise
			%s
			GROUP BY DATE(created_at), exercise_id
			HAVING COUNT(*) > 0 AND SUM(kilos * reps) > 0
			ORDER BY DATE(created_at) DESC, exercise_id
			LIMIT %d;
		`, whereClause, limit)
	} else {
		query = fmt.Sprintf(`
			SELECT 
				DATE(created_at)::text as date,
				AVG(kilos)::numeric(10,2) as avg_weight,
				MAX(kilos) as max_weight,
				SUM(kilos * reps)::numeric(10,2) as total_volume,
				COUNT(*) as exercise_count
			FROM exercise
			%s
			GROUP BY DATE(created_at)
			HAVING COUNT(*) > 0 AND SUM(kilos * reps) > 0
			ORDER BY DATE(created_at) DESC
			LIMIT %d;
		`, whereClause, limit)
	}

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query progress for period: %w", err)
	}
	defer rows.Close()

	var progress []ProgressData
	for rows.Next() {
		var pd ProgressData
		var dateStr string
		var avgWeight float64
		var maxWeight int
		var totalVolume float64
		var exerciseCount int

		if groupByExercise {
			var exerciseID string
			if err := rows.Scan(&dateStr, &exerciseID, &avgWeight, &maxWeight, &totalVolume, &exerciseCount); err != nil {
				return nil, fmt.Errorf("scan progress row: %w", err)
			}
			pd.ExerciseID = exerciseID
		} else {
			if err := rows.Scan(&dateStr, &avgWeight, &maxWeight, &totalVolume, &exerciseCount); err != nil {
				return nil, fmt.Errorf("scan progress row: %w", err)
			}
		}

		date, parseErr := time.Parse("2006-01-02", dateStr)
		if parseErr != nil {
			return nil, fmt.Errorf("parse date %s: %w", dateStr, parseErr)
		}
		pd.Date = date
		pd.AvgWeight = avgWeight
		pd.MaxWeight = maxWeight
		pd.TotalVolume = totalVolume
		pd.ExerciseCount = exerciseCount
		progress = append(progress, pd)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	slices.Reverse(progress)

	if progress == nil {
		progress = make([]ProgressData, 0)
	}

	return progress, nil
}

// GetProgressionRate calculates progression rate by comparing current period with past period.
// days parameter specifies the period length (e.g., 30, 60, or 90 days).
// exerciseIDs is optional - when non-empty, filters to those exercise types.
func (r *Repo) GetProgressionRate(ctx context.Context, muscleGroup string, exerciseIDs []string, days int) (_ *ProgressionRateData, err error) {
	ctx, span := tracing.GlobalTracer.Start(ctx, "repo.gymstats.progression_rate")
	defer func() {
		tracing.EndSpanWithErrCheck(span, err)
	}()
	span.SetAttributes(attribute.String("muscle_group", muscleGroup))
	span.SetAttributes(attribute.Int("days", days))
	if len(exerciseIDs) > 0 {
		span.SetAttributes(attribute.StringSlice("exercise_ids", exerciseIDs))
	}

	now := time.Now()
	currentPeriodEnd := now
	currentPeriodStart := now.AddDate(0, 0, -days)
	pastPeriodEnd := currentPeriodStart
	pastPeriodStart := pastPeriodEnd.AddDate(0, 0, -days)

	// Build WHERE conditions and args for current period
	currentConditions := []string{
		"created_at >= $1::timestamptz",
		"created_at < $2::timestamptz",
		"(metadata->>'env' = 'prod' OR metadata->>'env' = 'production')",
		"(metadata->>'testing' IS NULL OR metadata->>'testing' != 'true')",
		"(metadata->>'test' IS NULL OR metadata->>'test' != 'true')",
	}
	currentArgs := []interface{}{currentPeriodStart, currentPeriodEnd}
	argIndex := 3

	if muscleGroup != "all" {
		currentConditions = append(currentConditions, fmt.Sprintf("muscle_group = $%d", argIndex))
		currentArgs = append(currentArgs, muscleGroup)
		argIndex++
	}

	if len(exerciseIDs) == 1 {
		currentConditions = append(currentConditions, fmt.Sprintf("exercise_id = $%d", argIndex))
		currentArgs = append(currentArgs, exerciseIDs[0])
		argIndex++
	} else if len(exerciseIDs) > 1 {
		placeholders := make([]string, len(exerciseIDs))
		for i := range exerciseIDs {
			placeholders[i] = fmt.Sprintf("$%d", argIndex)
			currentArgs = append(currentArgs, exerciseIDs[i])
			argIndex++
		}
		currentConditions = append(currentConditions, "exercise_id IN ("+strings.Join(placeholders, ",")+")")
	}

	currentWhereClause := "WHERE " + strings.Join(currentConditions, " AND ")

	currentQuery := fmt.Sprintf(`
		SELECT 
			COALESCE(AVG(kilos), 0)::numeric(10,2) as avg_weight,
			COALESCE(MAX(kilos), 0) as max_weight,
			COALESCE(SUM(kilos * reps), 0)::numeric(10,2) as total_volume,
			COUNT(*) as exercise_count
		FROM exercise
		%s;
	`, currentWhereClause)

	var currentAvgWeight, currentTotalVolume float64
	var currentMaxWeight, currentExerciseCount int

	err = r.db.QueryRow(ctx, currentQuery, currentArgs...).Scan(
		&currentAvgWeight, &currentMaxWeight, &currentTotalVolume, &currentExerciseCount,
	)
	if err != nil {
		return nil, fmt.Errorf("query current period: %w", err)
	}

	// Build WHERE conditions and args for past period
	pastConditions := []string{
		"created_at >= $1::timestamptz",
		"created_at < $2::timestamptz",
		"(metadata->>'env' = 'prod' OR metadata->>'env' = 'production')",
		"(metadata->>'testing' IS NULL OR metadata->>'testing' != 'true')",
		"(metadata->>'test' IS NULL OR metadata->>'test' != 'true')",
	}
	pastArgs := []interface{}{pastPeriodStart, pastPeriodEnd}
	pastArgIndex := 3

	if muscleGroup != "all" {
		pastConditions = append(pastConditions, fmt.Sprintf("muscle_group = $%d", pastArgIndex))
		pastArgs = append(pastArgs, muscleGroup)
		pastArgIndex++
	}

	if len(exerciseIDs) == 1 {
		pastConditions = append(pastConditions, fmt.Sprintf("exercise_id = $%d", pastArgIndex))
		pastArgs = append(pastArgs, exerciseIDs[0])
		pastArgIndex++
	} else if len(exerciseIDs) > 1 {
		placeholders := make([]string, len(exerciseIDs))
		for i := range exerciseIDs {
			placeholders[i] = fmt.Sprintf("$%d", pastArgIndex)
			pastArgs = append(pastArgs, exerciseIDs[i])
			pastArgIndex++
		}
		pastConditions = append(pastConditions, "exercise_id IN ("+strings.Join(placeholders, ",")+")")
	}

	pastWhereClause := "WHERE " + strings.Join(pastConditions, " AND ")

	pastQuery := fmt.Sprintf(`
		SELECT 
			COALESCE(AVG(kilos), 0)::numeric(10,2) as avg_weight,
			COALESCE(MAX(kilos), 0) as max_weight,
			COALESCE(SUM(kilos * reps), 0)::numeric(10,2) as total_volume,
			COUNT(*) as exercise_count
		FROM exercise
		%s;
	`, pastWhereClause)

	var pastAvgWeight, pastTotalVolume float64
	var pastMaxWeight, pastExerciseCount int

	err = r.db.QueryRow(ctx, pastQuery, pastArgs...).Scan(
		&pastAvgWeight, &pastMaxWeight, &pastTotalVolume, &pastExerciseCount,
	)
	if err != nil {
		return nil, fmt.Errorf("query past period: %w", err)
	}

	// Calculate changes
	avgWeightChange := currentAvgWeight - pastAvgWeight
	var avgWeightChangePercent float64
	if pastAvgWeight > 0 {
		avgWeightChangePercent = (avgWeightChange / pastAvgWeight) * 100
	}

	maxWeightChange := currentMaxWeight - pastMaxWeight
	var maxWeightChangePercent float64
	if pastMaxWeight > 0 {
		maxWeightChangePercent = (float64(maxWeightChange) / float64(pastMaxWeight)) * 100
	}

	totalVolumeChange := currentTotalVolume - pastTotalVolume
	var totalVolumeChangePercent float64
	if pastTotalVolume > 0 {
		totalVolumeChangePercent = (totalVolumeChange / pastTotalVolume) * 100
	}

	exerciseCountChange := currentExerciseCount - pastExerciseCount

	return &ProgressionRateData{
		Period:                    fmt.Sprintf("%d", days),
		CurrentAvgWeight:          currentAvgWeight,
		PastAvgWeight:             pastAvgWeight,
		AvgWeightChange:           avgWeightChange,
		AvgWeightChangePercent:   avgWeightChangePercent,
		CurrentMaxWeight:         currentMaxWeight,
		PastMaxWeight:            pastMaxWeight,
		MaxWeightChange:          maxWeightChange,
		MaxWeightChangePercent:   maxWeightChangePercent,
		CurrentTotalVolume:       currentTotalVolume,
		PastTotalVolume:          pastTotalVolume,
		TotalVolumeChange:        totalVolumeChange,
		TotalVolumeChangePercent: totalVolumeChangePercent,
		CurrentExerciseCount:     currentExerciseCount,
		PastExerciseCount:        pastExerciseCount,
		ExerciseCountChange:      exerciseCountChange,
	}, nil
}
