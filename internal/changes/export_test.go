package changes

import "context"

// Through is the environment git gets to reach address.
func Through(r *Reader, address string) ([]string, error) {
	by, err := r.through(context.Background(), address)

	return by.env, err
}
