package target

import (
	"errors"
	"strconv"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

// SQLState extracts the SQLSTATE (Postgres error class+code, or the MySQL
// error code/state) from a driver error, unwrapping fmt.Errorf chains. ""
// when the error carries no SQLSTATE — the log layer always includes the
// attribute so absence is explicit.
func SQLState(err error) string {
	if err == nil {
		return ""
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		if myErr.SQLState != [5]byte{} {
			return string(myErr.SQLState[:])
		}
		return strconv.Itoa(int(myErr.Number))
	}
	return ""
}
