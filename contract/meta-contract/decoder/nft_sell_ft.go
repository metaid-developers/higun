package decoder

import (
	"encoding/binary"
	"encoding/hex"

	"github.com/btcsuite/btcd/chaincfg"
)

// Proto-102 (NFT_SELL_FT) data part layout, mirroring mvcswap-core tslib/nftSellFtProto.ts.
// The data part sits at the very end of the locking script inside the envelope
//   0x6a 0x4c 0xa9  (OP_RETURN OP_PUSHDATA1 169)
// and its 169 raw bytes are, front to back:
//   salt(8) nftCodeHash(20) nftGenesis(20) tokenIndex(u64le) sellerAddress(20)
//   ftCodeHash(20) ftTokenID(20) tokenAmount(u64le) nftID(20)
//   protoVersion(u32le=1) protoType(u32le=102) 'metacontract'(12) dataLenTag(u32le) 0xff
// The final 5 bytes are Common.buildScriptData's data-version trailer
// (u32le(dataLen+pushLen) + 0xff); for proto 102 the u32 is always 166.
const (
	NftSellFtProtoType    = 102
	NftSellFtProtoVersion = 1
	NftSellFtRawDataLen   = 169
	nftSellFtEnvelopeLen  = 3 // 6a 4c a9

	nftSellFtOffSalt          = 0
	nftSellFtOffNftCodeHash   = 8
	nftSellFtOffNftGenesis    = 28
	nftSellFtOffTokenIndex    = 48
	nftSellFtOffSellerAddress = 56
	nftSellFtOffFtCodeHash    = 76
	nftSellFtOffFtTokenID     = 96
	nftSellFtOffTokenAmount   = 116
	nftSellFtOffNftID         = 124
	nftSellFtOffProtoVersion  = 144
	nftSellFtOffProtoType     = 148
	nftSellFtOffFlag          = 152
	nftSellFtOffDataVersion   = 164 // u32le(166) then 0xff at 168
)

var nftSellFtProtoFlag = []byte("metacontract")

// NFTSellFtUtxoInfo holds the decoded fields of an FT-priced NFT listing (proto 102).
type NFTSellFtUtxoInfo struct {
	CodeHash        string // nft codeHash
	Genesis         string // nft genesis
	TokenIndex      uint64
	Price           uint64 // ft tokenAmount (raw units)
	ContractAddress string // hash160(full script) as MVC address
	Address         string // seller address (MVC address)
	Salt            string // 8-byte salt hex
	FtCodeHash      string
	FtTokenID       string
	NftID           string
}

// IsNftSellFtContract reports whether the script carries a strict proto-102 data part.
// It is envelope/header/length strict and does not inspect the contract code region,
// so it can never match a 65537 NftSell script (whose data is longer and ends differently).
func IsNftSellFtContract(script []byte) bool {
	return parseNftSellFtData(script) != nil
}

// parseNftSellFtData returns the 169 raw data bytes when the script tail is a
// strict proto-102 data part, or nil.
func parseNftSellFtData(script []byte) []byte {
	n := len(script)
	if n < NftSellFtRawDataLen+nftSellFtEnvelopeLen+1 {
		return nil
	}
	envPos := n - NftSellFtRawDataLen - nftSellFtEnvelopeLen
	if script[envPos] != 0x6a || script[envPos+1] != 0x4c || script[envPos+2] != byte(NftSellFtRawDataLen) {
		return nil
	}
	data := script[envPos+nftSellFtEnvelopeLen:]
	if binary.LittleEndian.Uint32(data[nftSellFtOffProtoVersion:]) != NftSellFtProtoVersion {
		return nil
	}
	if binary.LittleEndian.Uint32(data[nftSellFtOffProtoType:]) != NftSellFtProtoType {
		return nil
	}
	flag := data[nftSellFtOffFlag : nftSellFtOffFlag+12]
	for i, b := range nftSellFtProtoFlag {
		if flag[i] != b {
			return nil
		}
	}
	// data-version trailer: u32le(166) + 0xff
	if binary.LittleEndian.Uint32(data[nftSellFtOffDataVersion:]) != 166 || data[NftSellFtRawDataLen-1] != 0xff {
		return nil
	}
	return data
}

// ExtractNFTSellFtUtxoInfo decodes a proto-102 listing script. Returns (nil, nil)
// when the script is not proto 102.
func ExtractNFTSellFtUtxoInfo(script []byte, param *chaincfg.Params) (*NFTSellFtUtxoInfo, error) {
	data := parseNftSellFtData(script)
	if data == nil {
		return nil, nil
	}

	info := &NFTSellFtUtxoInfo{
		CodeHash:   hex.EncodeToString(data[nftSellFtOffNftCodeHash : nftSellFtOffNftCodeHash+20]),
		Genesis:    hex.EncodeToString(data[nftSellFtOffNftGenesis : nftSellFtOffNftGenesis+20]),
		TokenIndex: binary.LittleEndian.Uint64(data[nftSellFtOffTokenIndex:]),
		Price:      binary.LittleEndian.Uint64(data[nftSellFtOffTokenAmount:]),
		Salt:       hex.EncodeToString(data[nftSellFtOffSalt : nftSellFtOffSalt+8]),
		FtCodeHash: hex.EncodeToString(data[nftSellFtOffFtCodeHash : nftSellFtOffFtCodeHash+20]),
		FtTokenID:  hex.EncodeToString(data[nftSellFtOffFtTokenID : nftSellFtOffFtTokenID+20]),
		NftID:      hex.EncodeToString(data[nftSellFtOffNftID : nftSellFtOffNftID+20]),
	}

	contractAddress, err := Hash160ToAddress(script, param)
	if err != nil {
		return nil, err
	}
	info.ContractAddress = contractAddress

	sellerAddress, err := PkhToAddress(hex.EncodeToString(data[nftSellFtOffSellerAddress:nftSellFtOffSellerAddress+20]), param)
	if err != nil {
		return nil, err
	}
	info.Address = sellerAddress

	return info, nil
}
