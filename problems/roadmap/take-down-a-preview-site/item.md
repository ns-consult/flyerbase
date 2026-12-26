# Take down a preview site when you're done with it

`flyerbase hosting remove www pr-12` takes the preview channel `pr-12` of the site `www` down. A running hosting server stops serving its address within seconds, without a restart, and `flyerbase hosting channels www` no longer lists it. Deploying to that channel again brings it back. Taking down a channel that doesn't exist says so and changes nothing.

The site's other channels stay as they are, also when they serve the same release. The channel `live` is never taken down by this command: it refuses and says why.
