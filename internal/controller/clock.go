// SPDX-License-Identifier: AGPL-3.0-only

package controller

import "time"

// systemNow is the controllers' clock when a reconciler has no Now of its
// own.
var systemNow = time.Now
