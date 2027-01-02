package tables

// ownerFromColumns returns the owner the first set column names, as the owner pair records it.
func ownerFromColumns(columns ...struct {
	ownerType string
	id        *string
}) (*string, *string) {
	for _, c := range columns {
		if c.id != nil && *c.id != "" {
			return new(c.ownerType), new(*c.id)
		}
	}
	return nil, nil
}

// ownerColumn pairs an owner kind with the column naming it.
func ownerColumn(ownerType string, id *string) struct {
	ownerType string
	id        *string
} {
	return struct {
		ownerType string
		id        *string
	}{ownerType, id}
}
