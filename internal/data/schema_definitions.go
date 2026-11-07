package data

import "slices"

// MergeSQLiteSchemaDefinitions validates reviewed metadata additions without
// registering them or executing schema SQL. Existing markers never remap.
func MergeSQLiteSchemaDefinitions(retained, proposed []SQLiteSchemaDefinition, artifacts []SchemaArtifact) ([]SQLiteSchemaDefinition, error) {
	if len(retained) > 16*128 || len(proposed) > 16*128 {
		return nil, ErrInvalid
	}
	result := slices.Clone(retained)
	known := map[[2]string]string{}
	for _, d := range retained {
		key := [2]string{string(d.Database), d.Marker}
		if !validReviewedDefinition(d) || known[key] != "" {
			return nil, ErrInvalid
		}
		known[key] = d.CatalogSHA256
	}
	seen := map[[2]string]bool{}
	for _, d := range proposed {
		key := [2]string{string(d.Database), d.Marker}
		if !validReviewedDefinition(d) || seen[key] {
			return nil, ErrInvalid
		}
		seen[key] = true
		old := known[key]
		if old != "" && old != d.CatalogSHA256 {
			return nil, ErrInvalid
		}
		if old != "" {
			continue
		}
		if !reviewedDefinitionArtifact(d, artifacts) {
			return nil, ErrInvalid
		}
		if len(result) == 16*128 {
			return nil, ErrInvalid
		}
		known[key] = d.CatalogSHA256
		result = append(result, d)
	}
	return result, nil
}
func validReviewedDefinition(d SQLiteSchemaDefinition) bool {
	return ValidMarker(d.Marker) && ValidCatalogHash(d.CatalogSHA256) && (d.Marker != EmptyMarker || d.CatalogSHA256 == EmptyCatalogSHA256) && namePattern.MatchString(string(d.Database))
}
func reviewedDefinitionArtifact(d SQLiteSchemaDefinition, artifacts []SchemaArtifact) bool {
	count := 0
	for _, a := range artifacts {
		if a.Definition == d && len(a.Digest) == 71 && a.Digest[:7] == "sha256:" && ValidCatalogHash(a.Digest[7:]) {
			count++
		}
	}
	return count == 1
}
