package datasets

import (
	"context"
	"encoding/json"
	"maps"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// SDKRow is one row an SDK sent. ID is the SDK's own id for the row ("" for none): a row sent
// again with the same id replaces the one written before instead of adding another. Cells are
// keyed by column ID or name, as for AddRows. Values, keyed the same way, holds the JSON text of
// the value an SDK sent for a cell whose text alone does not say its JSON type; it is kept beside
// the cells and read back with SDKValues.
type SDKRow struct {
	ID     string
	Cells  map[string]string
	Values map[string]string
}

// DeleteSDKRows removes the rows an SDK deletes by its own row ids, as a dashboard delete does: a
// saved version keeps reading them. An id that names no current row is skipped. Count is how many
// rows were removed.
func (s *Service) DeleteSDKRows(ctx context.Context, id string, sdkRowIDs []string, actor string) (*WriteResult, error) {
	if len(sdkRowIDs) == 0 {
		return nil, invalid("at least one row id is required")
	}
	if len(sdkRowIDs) > MaxRowsPerRequest {
		return nil, invalid("at most %d rows can be deleted in one call", MaxRowsPerRequest)
	}
	result := &WriteResult{}
	version, err := s.write(ctx, id, actor, func(tx configstore.EvalDatasetTx) error {
		deleted, err := tx.DeleteSDKRows(sdkRowIDs)
		result.Count = deleted
		return err
	})
	if err != nil {
		return nil, err
	}
	return result.saved(version), nil
}

// MaxSDKRowIDLength is the longest id an SDK may give a row, in characters: the width of the
// column that stores it.
const MaxSDKRowIDLength = 255

// PutSDKRows writes rows an SDK sent: a row whose ID names a current row of the dataset replaces
// that row's cells, and any other row is appended. Two rows with one ID in a call are written
// once, with the later one's cells. The rows come back as stored, with their cells decoded. Count
// is how many of them the call wrote: a row sent again with the cells and values it already holds
// is returned and not counted.
//
// roles, when given, are the columns the rows are written to and the type each must have. They are
// checked against the columns read inside the write, so a column renamed or retyped since the
// caller last looked is refused instead of receiving a value meant for another role.
func (s *Service) PutSDKRows(ctx context.Context, id string, rows []SDKRow, actor string, roles ...ColumnSpec) (*WriteResult, error) {
	if len(rows) == 0 {
		return nil, invalid("at least one row is required")
	}
	if len(rows) > MaxRowsPerRequest {
		return nil, invalid("at most %d rows can be added in one call", MaxRowsPerRequest)
	}
	for _, row := range rows {
		if utf8.RuneCountInString(row.ID) > MaxSDKRowIDLength {
			return nil, invalid("a row id must be at most %d characters", MaxSDKRowIDLength)
		}
	}
	result := &WriteResult{}
	version, err := s.write(ctx, id, actor, func(tx configstore.EvalDatasetTx) error {
		stored, err := tx.Columns()
		if err != nil {
			return err
		}
		columns := toColumns(stored)
		if err := checkColumnRoles(columns, roles); err != nil {
			return err
		}
		encoded := make([]configstore.EvalDatasetSDKRow, len(rows))
		for i, row := range rows {
			cells, err := resolveCells(columns, row.Cells)
			if err != nil {
				return err
			}
			// An empty cell is not stored, as AddRows does not store one.
			maps.DeleteFunc(cells, func(_, v string) bool { return v == "" })
			values, err := encodeSDKValues(columns, row.Values)
			if err != nil {
				return err
			}
			encoded[i] = configstore.EvalDatasetSDKRow{SDKRowID: row.ID, CellsJSON: EncodeCellsMap(columns, cells), SDKValuesJSON: values}
		}
		written, changed, err := tx.PutSDKRows(encoded)
		if err != nil {
			return err
		}
		for i := range written {
			if err := decodeRow(&written[i], columns); err != nil {
				return err
			}
		}
		result.Rows, result.Count = written, int64(changed)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result.saved(version), nil
}

// checkColumnRoles refuses columns that lack one of the named columns or hold it with another type.
func checkColumnRoles(columns []Column, roles []ColumnSpec) error {
	for _, role := range roles {
		column, ok := findColumnByName(columns, role.Name)
		if !ok || column.Type != role.Type {
			return invalid("the dataset's %s column changed while the rows were being written; check its columns and send the rows again", role.Name)
		}
	}
	return nil
}

// findColumnByName finds a column by its exact name.
func findColumnByName(columns []Column, name string) (Column, bool) {
	for _, column := range columns {
		if column.Name == name {
			return column, true
		}
	}
	return Column{}, false
}

// encodeSDKValues keys an SDK row's values by column ID and encodes them as one JSON object. It
// is "" when there are none. Each value must be JSON text.
func encodeSDKValues(columns []Column, values map[string]string) (string, error) {
	if len(values) == 0 {
		return "", nil
	}
	byID := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		column, ok := findColumn(columns, key)
		if !ok {
			return "", invalid("%q is not a column of this dataset", key)
		}
		if !json.Valid([]byte(value)) {
			return "", invalid("the value kept for column %q is not valid JSON", column.Name)
		}
		byID[column.ID] = json.RawMessage(value)
	}
	data, err := providerUtils.MarshalSorted(byID)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// findColumn finds a column by ID, then by name.
func findColumn(columns []Column, key string) (Column, bool) {
	for _, column := range columns {
		if column.ID == key {
			return column, true
		}
	}
	for _, column := range columns {
		if column.Name == key {
			return column, true
		}
	}
	return Column{}, false
}

// SDKValues returns the JSON values an SDK sent for a row's cells, keyed by column ID: only the
// cells whose text alone does not say the value's JSON type have one. It is nil for a row with
// none, or whose kept values cannot be read.
func SDKValues(row *tables.TableEvalDatasetRow) map[string]json.RawMessage {
	if row == nil || row.SDKValuesJSON == "" {
		return nil
	}
	var values map[string]json.RawMessage
	if json.Unmarshal([]byte(row.SDKValuesJSON), &values) != nil {
		return nil
	}
	return values
}
