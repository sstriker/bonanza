package local

import (
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
)

type tagRecordArrayFactory struct{}

// TagRecordArrayFactory is capable of creating backing stores for Tag
// Store. These backing stores can either reside in memory or on
// disk.
//
// The expiration data that is passed to maps of tags is the key that
// is looked up or inserted. Records are only returned by Get() if
// their key matches, so record arrays only need to validate the
// signatures of records having that key.
var TagRecordArrayFactory lossymap.RecordArrayFactory[tag.Key, ValueWithLease, tag.Key] = tagRecordArrayFactory{}

func (tagRecordArrayFactory) GetBlockDeviceBackedRecordSize() int {
	return blockDeviceBackedReferenceTagRecordSize
}

func (tagRecordArrayFactory) NewInMemoryRecordArray(entries int) lossymap.RecordArray[tag.Key, ValueWithLease, tag.Key] {
	return inMemoryTagRecordArray{
		base: lossymap.NewSimpleRecordArray[tag.Key, ValueWithLease](entries),
	}
}

func (tagRecordArrayFactory) NewBlockDeviceBackedRecordArray(blockDevice blockdevice.BlockDevice) lossymap.RecordArray[tag.Key, ValueWithLease, tag.Key] {
	return NewBlockDeviceBackedReferenceTagRecordArray(blockDevice)
}

// inMemoryTagRecordArray stores tags in memory. Only tags whose
// signature is validated are inserted, so they are not validated
// again when they are read back.
type inMemoryTagRecordArray struct {
	base lossymap.RecordArray[tag.Key, ValueWithLease, struct{}]
}

func (ra inMemoryTagRecordArray) Get(index uint64, unused tag.Key) (lossymap.Record[tag.Key, ValueWithLease], error) {
	return ra.base.Get(index, struct{}{})
}

func (ra inMemoryTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], unused tag.Key) error {
	return ra.base.Put(index, record, struct{}{})
}

func (ra inMemoryTagRecordArray) Drop(record lossymap.Record[tag.Key, ValueWithLease], unused tag.Key) {
	ra.base.Drop(record, struct{}{})
}
