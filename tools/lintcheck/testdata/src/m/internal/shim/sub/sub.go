package sub

import "example.com/dep" // want `the shim may import only`

const Y = dep.X
