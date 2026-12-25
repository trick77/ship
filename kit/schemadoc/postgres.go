package schemadoc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The catalog queries, all on current_schema(). A table is $1, its regclass built with quote_ident so mixed-case
// names resolve. Column lists come back as one string joined by U+001F (no array support needed from the driver;
// an index expression may hold commas, never that). A relation an extension owns (PostGIS' spatial_ref_sys and
// geometry_columns, pg_stat_statements' views, in the schema it was created in) is the extension's, not the schema's:
// left out, or the doc would change with the extension's version.
const (
	qPostgresTables = `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND ` + pgNotExtension + `
		ORDER BY c.relname`
	qPostgresViews = `SELECT c.relname, c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relkind IN ('v', 'm') AND ` + pgNotExtension + `
		ORDER BY c.relname`
	// TimescaleDB's continuous aggregates are views to pg_class: its catalog names them (user_view_*, the same in
	// 1.x and 2.x; the information view's columns are not), asked only where it is.
	qPostgresHasTimescale = `SELECT to_regclass('_timescaledb_catalog.continuous_agg') IS NOT NULL`
	qPostgresCaggs        = `SELECT user_view_name::text FROM _timescaledb_catalog.continuous_agg
		WHERE user_view_schema = current_schema()`
	pgNotExtension = `NOT EXISTS (SELECT 1 FROM pg_depend dep
			WHERE dep.classid = 'pg_class'::regclass AND dep.objid = c.oid AND dep.deptype = 'e')`
	// The key's columns by table too: another table's foreign key may have the primary key's name.
	qPostgresColumns = `SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
			pg_get_expr(d.adbin, d.adrelid), a.attidentity::text, a.attgenerated::text,
			COALESCE((SELECT k.ordinal_position FROM information_schema.table_constraints tc
				JOIN information_schema.key_column_usage k
					ON k.constraint_schema = tc.constraint_schema AND k.constraint_name = tc.constraint_name
						AND k.table_name = tc.table_name
				WHERE tc.table_schema = current_schema() AND tc.table_name = $1
					AND tc.constraint_type = 'PRIMARY KEY' AND k.column_name = a.attname), 0)
		FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = to_regclass(quote_ident(current_schema()) || '.' || quote_ident($1))
			AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`
	qPostgresForeignKeys = `SELECT con.conname, ref.relname,
			array_to_string(ARRAY(SELECT a.attname FROM unnest(con.conkey) WITH ORDINALITY AS k(n, o)
				JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.n ORDER BY k.o), chr(31)),
			array_to_string(ARRAY(SELECT a.attname FROM unnest(con.confkey) WITH ORDINALITY AS k(n, o)
				JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.n ORDER BY k.o), chr(31)),
			con.confupdtype::text, con.confdeltype::text
		FROM pg_constraint con JOIN pg_class ref ON ref.oid = con.confrelid
		WHERE con.contype = 'f' AND con.conrelid = to_regclass(quote_ident(current_schema()) || '.' || quote_ident($1))
		ORDER BY con.conname`
	// pg_get_indexdef with a column number drops the column's ordering: indoption (int2vector, 0-based) carries it,
	// pgOrdering spells it.
	qPostgresIndexes = `SELECT ic.relname, ix.indisunique,
			array_to_string(ARRAY(SELECT pg_get_indexdef(ix.indexrelid, g, true)
				FROM generate_series(1, ix.indnkeyatts) AS g ORDER BY g), chr(31)),
			array_to_string(ARRAY(SELECT ix.indoption[g - 1]
				FROM generate_series(1, ix.indnkeyatts) AS g ORDER BY g), chr(31)),
			array_to_string(ARRAY(SELECT COALESCE(a.attname, '')
				FROM unnest(ix.indkey::int2[]) WITH ORDINALITY AS k(n, o)
				LEFT JOIN pg_attribute a ON a.attrelid = ix.indrelid AND a.attnum = k.n
				WHERE k.o <= ix.indnkeyatts ORDER BY k.o), chr(31)),
			COALESCE(pg_get_expr(ix.indpred, ix.indrelid, true), '')
		FROM pg_index ix JOIN pg_class ic ON ic.oid = ix.indexrelid
		WHERE ix.indrelid = to_regclass(quote_ident(current_schema()) || '.' || quote_ident($1))
			AND NOT ix.indisprimary
		ORDER BY ic.relname`
	qPostgresChecks = `SELECT quote_ident(con.conname), pg_get_constraintdef(con.oid, true) FROM pg_constraint con
		WHERE con.contype = 'c' AND con.conrelid = to_regclass(quote_ident(current_schema()) || '.' || quote_ident($1))
		ORDER BY con.conname`
)

const pgSep = "\x1f"

func describePostgres(ctx context.Context, db *sql.DB) (Schema, error) {
	var names []string
	err := queryRows(ctx, db, qPostgresTables, func(r *sql.Rows) error {
		var n string
		if err := r.Scan(&n); err != nil {
			return err
		}
		names = append(names, n)
		return nil
	})
	if err != nil {
		return Schema{}, fmt.Errorf("list tables: %w", err)
	}
	var s Schema
	for _, n := range names {
		if slices.Contains(skipped, n) {
			continue
		}
		t, err := describePostgresTable(ctx, db, n)
		if err != nil {
			return Schema{}, fmt.Errorf("describe %s: %w", n, err)
		}
		s.Tables = append(s.Tables, t)
	}
	caggs, err := postgresCaggs(ctx, db)
	if err != nil {
		return Schema{}, fmt.Errorf("list continuous aggregates: %w", err)
	}
	err = queryRows(ctx, db, qPostgresViews, func(r *sql.Rows) error {
		var v View
		if err := r.Scan(&v.Name, &v.Kind); err != nil {
			return err
		}
		switch {
		case caggs[v.Name]:
			v.Kind = "continuous aggregate"
		case v.Kind == "m":
			v.Kind = "materialized view"
		default:
			v.Kind = "view"
		}
		s.Views = append(s.Views, v)
		return nil
	})
	if err != nil {
		return Schema{}, fmt.Errorf("list views: %w", err)
	}
	return s, nil
}

// postgresCaggs is the names of the schema's TimescaleDB continuous aggregates, none without the extension.
func postgresCaggs(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	var has bool
	if err := db.QueryRowContext(ctx, qPostgresHasTimescale).Scan(&has); err != nil || !has {
		return nil, err
	}
	out := map[string]bool{}
	err := queryRows(ctx, db, qPostgresCaggs, func(r *sql.Rows) error {
		var n string
		if err := r.Scan(&n); err != nil {
			return err
		}
		out[n] = true
		return nil
	})
	return out, err
}

func describePostgresTable(ctx context.Context, db *sql.DB, name string) (Table, error) {
	t := Table{Name: name}
	err := queryRows(ctx, db, qPostgresColumns, func(r *sql.Rows) error {
		var c Column
		var def sql.NullString
		var identity, generated string
		if err := r.Scan(&c.Name, &c.Type, &c.NotNull, &def, &identity, &generated, &c.PK); err != nil {
			return err
		}
		c.Default, c.HasDefault = pgDefault(def, identity, generated)
		t.Columns = append(t.Columns, c)
		return nil
	}, name)
	if err != nil {
		return t, err
	}
	err = queryRows(ctx, db, qPostgresForeignKeys, func(r *sql.Rows) error {
		var conname, cols, refCols, onUpdate, onDelete string
		fk := ForeignKey{}
		if err := r.Scan(&conname, &fk.RefTable, &cols, &refCols, &onUpdate, &onDelete); err != nil {
			return err
		}
		fk.Columns, fk.RefColumns = strings.Split(cols, pgSep), strings.Split(refCols, pgSep)
		fk.OnUpdate, fk.OnDelete = pgAction(onUpdate), pgAction(onDelete)
		t.ForeignKeys = append(t.ForeignKeys, fk)
		return nil
	}, name)
	if err != nil {
		return t, err
	}
	err = queryRows(ctx, db, qPostgresIndexes, func(r *sql.Rows) error {
		var i Index
		var cols, opts, keys string
		if err := r.Scan(&i.Name, &i.Unique, &cols, &opts, &keys, &i.Where); err != nil {
			return err
		}
		i.Columns, i.Keys = strings.Split(cols, pgSep), strings.Split(keys, pgSep)
		for n, o := range strings.Split(opts, pgSep) {
			if n < len(i.Columns) {
				i.Columns[n] += pgOrdering(o)
			}
		}
		t.Indexes = append(t.Indexes, i)
		return nil
	}, name)
	if err != nil {
		return t, err
	}
	err = queryRows(ctx, db, qPostgresChecks, func(r *sql.Rows) error {
		var con, check string
		if err := r.Scan(&con, &check); err != nil {
			return err
		}
		// Postgres names every constraint (t_col_check when unnamed): DROP CONSTRAINT needs it.
		t.Checks = append(t.Checks, "CONSTRAINT "+con+" "+check)
		return nil
	}, name)
	return t, err
}

// pgDefault is a column's Default and HasDefault. An identity column has no default expression, its sequence fills
// it; a generated column's expression sits where a default's would (pg_attrdef) and is no default.
func pgDefault(def sql.NullString, identity, generated string) (string, bool) {
	switch {
	case identity == "a":
		return "identity always", true
	case identity == "d":
		return "identity by default", true
	case generated != "":
		return "generated: " + def.String, true
	}
	return def.String, def.Valid
}

// pgOrdering spells an index column's indoption as CREATE INDEX does: " DESC" for bit 1 (INDOPTION_DESC), NULLS only
// where bit 2 (INDOPTION_NULLS_FIRST) departs from the direction's default (ASC: last, DESC: first).
func pgOrdering(opt string) string {
	o, err := strconv.Atoi(opt)
	if err != nil {
		return ""
	}
	desc, nullsFirst := o&1 != 0, o&2 != 0
	switch {
	case desc && !nullsFirst:
		return " DESC NULLS LAST"
	case desc:
		return " DESC"
	case nullsFirst:
		return " NULLS FIRST"
	}
	return ""
}

// pgAction spells pg_constraint's one-letter referential action as SQL does.
func pgAction(code string) string {
	switch code {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	}
	return code
}
