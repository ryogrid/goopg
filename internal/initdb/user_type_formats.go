package initdb

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// enumOIDsFeature says that the values of enum types are stored as the OIDs of
// their labels. Earlier versions stored the labels.
const enumOIDsFeature = "enum-oids"

// checkUserTypeFormats refuses a data directory with values that this version
// would read wrongly. One of an earlier version without such types can be used;
// record says to note in it that later ones have the format of this version.
func checkUserTypeFormats(dataDir string, cat *catalog.InMemory, record bool) error {
	have := readGoopgFeatures(dataDir)
	if len(have) == 0 || have[enumOIDsFeature] {
		return nil
	}
	if enums := cat.AllEnums(); len(enums) > 0 {
		return fmt.Errorf("goopg: database files are incompatible with server: "+
			"the data directory was initialized by an earlier version, which stored the values of enum types such as \"%s\" in another format; "+
			"dump it with that version and load the dump into a new data directory", enums[0].Name)
	}
	if !record {
		return nil
	}
	return addGoopgFeature(dataDir, enumOIDsFeature)
}
