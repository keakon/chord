package composer

import "fmt"

const InlineImagePlaceholderDisplay = "[image]"

func ImagePlaceholder(index int) string {
	if index <= 0 {
		index = 1
	}
	return fmt.Sprintf("[image%d]", index)
}
