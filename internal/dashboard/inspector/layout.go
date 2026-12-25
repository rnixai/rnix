package inspector

// ContentHeight returns the height of the scrollable lens area: the lines given
// to the Inspector minus its own header and footer. It is at least 1.
func ContentHeight(available, chrome int) int {
	return max(available-chrome, 1)
}
