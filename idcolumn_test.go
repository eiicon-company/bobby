package bobby

import (
	"github.com/stephenafamo/bob/dialect/mysql"

	models "github.com/eiicon-company/bobby/internal/testmodels"
)

// Both a plain expression and the typed column bob generates are accepted as
// the id column; this fails to compile if either stops satisfying IDColumn.
var (
	_ IDColumn = mysql.Expression{}
	_ IDColumn = models.Banners.Columns.ID
)
