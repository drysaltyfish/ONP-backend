package data

// nullText renders an optional string as a database argument.
func nullText(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
