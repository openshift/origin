package flags

import "github.com/spf13/pflag"

const MirroredImagesFlag = "mirrored-images"

// BindMirroredImages binds the optional mapping file used during test execution.
func BindMirroredImages(fs *pflag.FlagSet, path *string) {
	fs.StringVar(path, MirroredImagesFlag, "", "Path to a JSON object mapping original image pullspecs to mirrored pullspecs. Since: v1.2")
}
