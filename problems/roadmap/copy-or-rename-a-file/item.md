# Copy or rename a file without uploading it again

To rename a picture in a bucket, an app has to download it, upload it under the new name and delete the old one. For a large file that takes long, and the file can end up there twice.

`POST /v1/buckets/uploads/objects/users/alice/new.png?copyFrom=users/alice/old.png` makes the copy inside the store, with the same content and content type. It answers 201 with what an upload answers. With `&move=true` the old one is deleted after the new one is there. Both names are in the same bucket.

The rules decide as if it was done by hand: `readObject` on the old file, `writeObject` on the new one with its real size and type, and for a move `deleteObject` on the old one, all before anything is copied. Functions get the same events as for an upload and a delete.

A file that isn't there is 404, and one that already has the new name is replaced, as by an upload. The same name twice, a bad name, a body, or `move` with anything but `true` or `false` is refused. If the delete of a move fails, the answer is an error that says that both are there, and nothing is lost. Without `copyFrom` the request registers a file, as today.
