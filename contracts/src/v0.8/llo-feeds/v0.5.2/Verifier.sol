// SPDX-License-Identifier: MIT
pragma solidity 0.8.19;

import {ConfirmedOwner} from "../../shared/access/ConfirmedOwner.sol";

import {ITypeAndVersion} from "../../shared/interfaces/ITypeAndVersion.sol";

import {Common} from "../libraries/Common.sol";
import {IVerifier} from "../v0.5.1/interfaces/IVerifier.sol";
import {IVerifierProxy} from "../v0.5.1/interfaces/IVerifierProxy.sol";
import {IERC165} from "@openzeppelin/contracts@4.8.3/interfaces/IERC165.sol";

// OCR2 standard
uint256 constant MAX_NUM_ORACLES = 31;

/*
 * The verifier contract is used to verify offchain reports signed
 * by DONs. A report consists of a price, block number and feed Id. It
 * represents the observed price of an asset at a specified block number for
 * a feed. The verifier contract is used to verify that such reports have
 * been signed by the correct signers.
 *
 * It accepts two payload kinds under the same signers. A legacy payload is
 * signed per report, as in v0.5.1. A Merkle payload carries one leaf of a
 * bundle with its inclusion proof, and the signers sign the bundle root once.
 * The tag "LLO_MERKLE_V1" at the start of reportContext[1] selects the Merkle
 * path. The tree follows RFC 9162 with 0x00 and 0x01 domain prefixes for
 * leaves and nodes.
 **/
contract Verifier is IVerifier, ConfirmedOwner, ITypeAndVersion {
  // The first byte of the mask can be 0, because we only ever have 31 oracles
  uint256 internal constant ORACLE_MASK = 0x0001010101010101010101010101010101010101010101010101010101010101;

  /// @notice Tag at the start of reportContext[1] for a Merkle payload, and
  /// the prefix of the root signing message
  bytes13 internal constant MERKLE_TAG = "LLO_MERKLE_V1";
  /// @notice The signing family of EVM Merkle bundles, ReportFormatEVMMerkle
  uint32 internal constant FAMILY_EVM_MERKLE = 9;
  /// @notice Limit on the leaves of one bundle, which limits the proof to 14 hashes
  uint256 internal constant MAX_MERKLE_LEAVES = 16_384;
  /// @notice Length of the ABI head of a Merkle payload: the five legacy
  /// fields, leafCount, leafIndex, channelId, reportFormat and the proof offset
  uint256 internal constant MERKLE_HEAD_LENGTH = 384;

  enum Role {
    // Default role for an oracle address.  This means that the oracle address
    // is not a signer
    Unset,
    // Role given to an oracle address that is allowed to sign a report
    Signer
  }

  struct Signer {
    // Index of oracle in a configuration
    uint8 index;
    // The oracle's role
    Role role;
  }

  struct VerifierState {
    // The block number of the block the last time the configuration was updated.
    uint32 latestConfigBlockNumber;
    // Whether the config is deactivated
    bool isActive;
    // Fault tolerance
    uint8 f;
    // Number of signers
    uint8 oracleCount;
    // Map of signer addresses to oracles
    mapping(address => Signer) oracles;
  }

  /// @notice This event is emitted when a new report is verified.
  /// It is used to keep a historical record of verified reports.
  event ReportVerified(bytes32 indexed feedId, address requester);

  /// @notice This event is emitted whenever a new DON configuration is set.
  event ConfigSet(bytes32 indexed configDigest, address[] signers, uint8 f);

  /// @notice This event is
  event ConfigUpdated(bytes32 indexed configDigest, address[] prevSigners, address[] newSigners);

  /// @notice This event is emitted whenever a configuration is deactivated
  event ConfigDeactivated(bytes32 indexed configDigest);

  /// @notice This event is emitted whenever a configuration is activated
  event ConfigActivated(bytes32 indexed configDigest);

  /// @notice This error is thrown whenever an address tries
  /// to exeecute a transaction that it is not authorized to do so
  error AccessForbidden();

  /// @notice This error is thrown whenever a zero address is passed
  error ZeroAddress();

  /// @notice This error is thrown whenever the config digest
  /// is empty
  error DigestEmpty();

  /// @notice This error is thrown whenever the config digest
  /// passed in has not been set in this verifier
  /// @param configDigest The config digest that has not been set
  error DigestNotSet(bytes32 configDigest);

  /// @notice This error is thrown whenever the config digest
  /// has been deactivated
  /// @param configDigest The config digest that is inactive
  error DigestInactive(bytes32 configDigest);

  /// @notice This error is thrown whenever trying to set a config
  /// with a fault tolerance of 0
  error FaultToleranceMustBePositive();

  /// @notice This error is thrown whenever a report is signed
  /// with more than the max number of signers
  /// @param numSigners The number of signers who have signed the report
  /// @param maxSigners The maximum number of signers that can sign a report
  error ExcessSigners(uint256 numSigners, uint256 maxSigners);

  /// @notice This error is thrown whenever a report is signed
  /// with less than the minimum number of signers
  /// @param numSigners The number of signers who have signed the report
  /// @param minSigners The minimum number of signers that need to sign a report
  error InsufficientSigners(uint256 numSigners, uint256 minSigners);

  /// @notice This error is thrown whenever a report is signed
  /// with an incorrect number of signers
  /// @param numSigners The number of signers who have signed the report
  /// @param expectedNumSigners The expected number of signers that need to sign
  /// a report
  error IncorrectSignatureCount(uint256 numSigners, uint256 expectedNumSigners);

  /// @notice This error is thrown whenever the R and S signer components
  /// have different lengths
  /// @param rsLength The number of r signature components
  /// @param ssLength The number of s signature components
  error MismatchedSignatures(uint256 rsLength, uint256 ssLength);

  /// @notice This error is thrown whenever setting a config with duplicate signatures
  error NonUniqueSignatures();

  /// @notice This error is thrown whenever a report fails to verify due to bad or duplicate signatures
  error BadVerification();

  /// @notice This error is thrown whenever a config digest is already set when setting the configuration
  error ConfigDigestAlreadySet();

  /// @notice This error is thrown whenever a Merkle payload is malformed or
  /// its proof does not match the tree shape
  error BadMerkleReport();

  /// @notice The address of the verifier proxy
  address private immutable i_verifierProxyAddr;

  /// @notice Verifier states keyed on config digest
  mapping(bytes32 => VerifierState) internal s_verifierStates;

  /// @param verifierProxyAddr The address of the VerifierProxy contract
  constructor(
    address verifierProxyAddr
  ) ConfirmedOwner(msg.sender) {
    if (verifierProxyAddr == address(0)) revert ZeroAddress();
    i_verifierProxyAddr = verifierProxyAddr;
  }

  modifier checkConfigValid(
    uint256 numSigners,
    uint256 f
  ) {
    if (f == 0) revert FaultToleranceMustBePositive();
    if (numSigners > MAX_NUM_ORACLES) revert ExcessSigners(numSigners, MAX_NUM_ORACLES);
    if (numSigners <= 3 * f) revert InsufficientSigners(numSigners, 3 * f + 1);
    _;
  }

  /// @inheritdoc IERC165
  function supportsInterface(
    bytes4 interfaceId
  ) external pure override returns (bool isVerifier) {
    return interfaceId == this.verify.selector;
  }

  /// @inheritdoc ITypeAndVersion
  function typeAndVersion() external pure override returns (string memory) {
    return "Verifier 2.1.0";
  }

  /// @inheritdoc IVerifier
  function verify(
    bytes calldata signedReport,
    address sender
  ) external override returns (bytes memory verifierResponse) {
    bytes memory reportData = _verify(signedReport);
    emit ReportVerified(bytes32(reportData), sender);
    return reportData;
  }

  /// @inheritdoc IVerifier
  function verifyView(
    bytes calldata signedReport
  ) external view override returns (bytes memory verifierResponse) {
    return _verify(signedReport);
  }

  /// @notice Internal verification logic shared by verify() and verifyView()
  /// @param signedReport The signed report to verify
  /// @return verifierResponse The verified report data
  function _verify(
    bytes calldata signedReport
  ) internal view returns (bytes memory verifierResponse) {
    if (msg.sender != i_verifierProxyAddr) revert AccessForbidden();
    (
      bytes32[3] memory reportContext,
      bytes memory reportData,
      bytes32[] memory rs,
      bytes32[] memory ss,
      bytes32 rawVs
    ) = abi.decode(signedReport, (bytes32[3], bytes, bytes32[], bytes32[], bytes32));

    // reportContext consists of:
    // reportContext[0]: ConfigDigest
    // reportContext[1]: legacy: 27 byte padding, 4-byte epoch and 1-byte round
    //                   Merkle: 13 byte tag, 11 byte padding, 8-byte seqNr
    // reportContext[2]: legacy: ExtraHash, Merkle: zero
    bytes32 configDigest = reportContext[0];

    VerifierState storage verifierState = s_verifierStates[configDigest];

    _validateReport(configDigest, rs, ss, verifierState);

    bytes32 hashedReport = keccak256(reportData);
    bytes32 h = bytes13(reportContext[1]) == MERKLE_TAG
      ? _merkleMessage(signedReport, reportContext, hashedReport)
      : keccak256(abi.encodePacked(hashedReport, reportContext));

    _verifySignatures(h, rs, ss, rawVs, verifierState);

    return reportData;
  }

  /// @notice Hashes an inner node, keccak256(0x01 ‖ left ‖ right)
  /// @dev Writes the 65 byte preimage past the free memory pointer without
  /// moving it, so each level reuses the same memory instead of allocating
  function _merkleNodeHash(
    bytes32 left,
    bytes32 right
  ) private pure returns (bytes32 h) {
    assembly ("memory-safe") {
      let p := mload(0x40)
      mstore8(p, 0x01)
      mstore(add(p, 1), left)
      mstore(add(p, 33), right)
      h := keccak256(p, 65)
    }
    return h;
  }

  /// @notice Rebuilds the bundle root from a Merkle payload and returns the
  /// message the signers signed over it
  /// @dev Reads the four uint32 head slots and the proof from calldata
  /// instead of decoding the payload a second time
  /// @param signedReport The Merkle payload
  /// @param reportContext The decoded report context of the payload
  /// @param hashedReport The keccak256 hash of the leaf report
  /// @return The keccak256 hash of the root signing message
  function _merkleMessage(
    bytes calldata signedReport,
    bytes32[3] memory reportContext,
    bytes32 hashedReport
  ) private pure returns (bytes32) {
    // Bytes 13 to 23 of reportContext[1] are padding, the last 8 are seqNr.
    // A zero padding and reportContext[2] give a report exactly one context.
    if (uint88(uint256(reportContext[1]) >> 64) != 0 || reportContext[2] != bytes32(0)) revert BadMerkleReport();
    if (signedReport.length < MERKLE_HEAD_LENGTH) revert BadMerkleReport();

    uint256 leafCount = uint256(bytes32(signedReport[224:256]));
    uint256 index = uint256(bytes32(signedReport[256:288]));
    if (leafCount == 0 || leafCount > MAX_MERKLE_LEAVES || index >= leafCount) revert BadMerkleReport();

    // Blocks scope the locals to stay clear of "stack too deep".
    bytes32 node;
    {
      uint256 channelId = uint256(bytes32(signedReport[288:320]));
      uint256 reportFormat = uint256(bytes32(signedReport[320:352]));
      if (channelId > type(uint32).max) revert BadMerkleReport();
      // EVMPremiumLegacy, EVMABIEncodeUnpacked, EVMStreamlined and
      // EVMABIEncodeUnpackedExpr. The leaf hash binds the format, so this
      // only rejects early.
      if (reportFormat != 1 && reportFormat != 4 && reportFormat != 6 && reportFormat != 7) revert BadMerkleReport();
      node = keccak256(
        abi.encodePacked(bytes1(0x00), FAMILY_EVM_MERKLE, uint32(reportFormat), uint32(channelId), hashedReport)
      );
    }

    // The proof is a bytes32[] at the offset in the last head slot.
    uint256 pos;
    uint256 end;
    {
      uint256 proofOffset = uint256(bytes32(signedReport[352:384]));
      if (proofOffset > signedReport.length - 32) revert BadMerkleReport();
      uint256 proofLength = uint256(bytes32(signedReport[proofOffset:proofOffset + 32]));
      pos = proofOffset + 32;
      if (proofLength > (signedReport.length - pos) / 32) revert BadMerkleReport();
      end = pos + 32 * proofLength;
    }

    // RFC 9162 inclusion proof: a node without a sibling at a level is
    // promoted unchanged. Unchecked: n is at most MAX_MERKLE_LEAVES and
    // pos < end <= signedReport.length, so nothing overflows and every
    // sibling read stays inside the payload.
    uint256 base;
    assembly {
      base := signedReport.offset
    }
    unchecked {
      for (uint256 n = leafCount; n > 1; n = (n + 1) >> 1) {
        if ((index ^ 1) < n) {
          if (pos == end) revert BadMerkleReport();
          bytes32 sibling;
          assembly {
            sibling := calldataload(add(base, pos))
          }
          node = index & 1 == 0 ? _merkleNodeHash(node, sibling) : _merkleNodeHash(sibling, node);
          pos += 32;
        }
        index >>= 1;
      }
    }
    if (pos != end) revert BadMerkleReport();

    uint64 seqNr = uint64(uint256(reportContext[1]));
    return keccak256(abi.encodePacked(MERKLE_TAG, reportContext[0], seqNr, FAMILY_EVM_MERKLE, uint32(leafCount), node));
  }

  /// @notice Validates parameters of the report
  /// @param configDigest Config digest from the report
  /// @param rs R components from the report
  /// @param ss S components from the report
  /// @param config Config for the given digest
  function _validateReport(
    bytes32 configDigest,
    bytes32[] memory rs,
    bytes32[] memory ss,
    VerifierState storage config
  ) private view {
    uint8 expectedNumSignatures = config.f + 1;

    if (!config.isActive) revert DigestInactive(configDigest);
    if (rs.length != expectedNumSignatures) revert IncorrectSignatureCount(rs.length, expectedNumSignatures);
    if (rs.length != ss.length) revert MismatchedSignatures(rs.length, ss.length);
  }

  /// @notice Verifies that a report has been signed by the correct
  /// signers and that enough signers have signed the reports.
  /// @param h The message the signers signed, legacy or Merkle
  /// @param rs ith element is the R components of the ith signature on report. Must have at most MAX_NUM_ORACLES
  /// entries
  /// @param ss ith element is the S components of the ith signature on report. Must have at most MAX_NUM_ORACLES
  /// entries
  /// @param rawVs ith element is the the V component of the ith signature
  /// @param config The config digest the report was signed for
  function _verifySignatures(
    bytes32 h,
    bytes32[] memory rs,
    bytes32[] memory ss,
    bytes32 rawVs,
    VerifierState storage config
  ) private view {
    // i-th byte counts number of sigs made by i-th signer
    uint256 signedCount;

    Signer memory o;
    address signerAddress;
    uint256 numSigners = rs.length;
    for (uint256 i; i < numSigners; ++i) {
      signerAddress = ecrecover(h, uint8(rawVs[i]) + 27, rs[i], ss[i]);
      o = config.oracles[signerAddress];
      if (o.role != Role.Signer) revert BadVerification();
      unchecked {
        signedCount += 1 << (8 * o.index);
      }
    }

    if (signedCount & ORACLE_MASK != signedCount) revert BadVerification();
  }

  /// @inheritdoc IVerifier
  function updateConfig(
    bytes32 configDigest,
    address[] calldata prevSigners,
    address[] calldata newSigners,
    uint8 f
  ) external override checkConfigValid(newSigners.length, f) onlyOwner {
    VerifierState storage config = s_verifierStates[configDigest];

    if (config.f == 0) revert DigestNotSet(configDigest);

    // We must be removing the number of signers that were originally set
    if (config.oracleCount != prevSigners.length) {
      revert NonUniqueSignatures();
    }

    for (uint256 i; i < prevSigners.length; ++i) {
      // Check the signers being removed are not zero address or duplicates
      if (config.oracles[prevSigners[i]].role == Role.Unset) {
        revert NonUniqueSignatures();
      }

      delete config.oracles[prevSigners[i]];
    }

    // Once signers have been cleared we can set the new signers
    _setConfig(configDigest, newSigners, f, new Common.AddressAndWeight[](0), true);

    emit ConfigUpdated(configDigest, prevSigners, newSigners);
  }

  /// @inheritdoc IVerifier
  function setConfig(
    bytes32 configDigest,
    address[] calldata signers,
    uint8 f,
    Common.AddressAndWeight[] memory recipientAddressesAndWeights
  ) external override checkConfigValid(signers.length, f) onlyOwner {
    _setConfig(configDigest, signers, f, recipientAddressesAndWeights, false);
  }

  function _setConfig(
    bytes32 configDigest,
    address[] calldata signers,
    uint8 f,
    Common.AddressAndWeight[] memory recipientAddressesAndWeights,
    bool _updateConfig
  ) internal {
    VerifierState storage verifierState = s_verifierStates[configDigest];

    if (verifierState.f > 0 && !_updateConfig) {
      revert ConfigDigestAlreadySet();
    }

    verifierState.latestConfigBlockNumber = uint32(block.number);
    verifierState.f = f;
    verifierState.isActive = true;
    verifierState.oracleCount = uint8(signers.length);

    for (uint8 i; i < signers.length; ++i) {
      address signerAddr = signers[i];
      if (signerAddr == address(0)) revert ZeroAddress();

      // All signer roles are unset by default for a new config digest.
      // Here the contract checks to see if a signer's address has already
      // been set to ensure that the group of signer addresses that will
      // sign reports with the config digest are unique.
      bool isSignerAlreadySet = verifierState.oracles[signerAddr].role != Role.Unset;
      if (isSignerAlreadySet) revert NonUniqueSignatures();
      verifierState.oracles[signerAddr] = Signer({role: Role.Signer, index: i});
    }

    if (!_updateConfig) {
      IVerifierProxy(i_verifierProxyAddr).setVerifier(bytes32(0), configDigest, recipientAddressesAndWeights);

      emit ConfigSet(configDigest, signers, f);
    }
  }

  /// @inheritdoc IVerifier
  function activateConfig(
    bytes32 configDigest
  ) external onlyOwner {
    VerifierState storage verifierState = s_verifierStates[configDigest];

    if (configDigest == bytes32("")) revert DigestEmpty();
    if (verifierState.f == 0) revert DigestNotSet(configDigest);
    verifierState.isActive = true;
    emit ConfigActivated(configDigest);
  }

  /// @inheritdoc IVerifier
  function deactivateConfig(
    bytes32 configDigest
  ) external onlyOwner {
    VerifierState storage verifierState = s_verifierStates[configDigest];

    if (configDigest == bytes32("")) revert DigestEmpty();
    if (verifierState.f == 0) revert DigestNotSet(configDigest);
    verifierState.isActive = false;
    emit ConfigDeactivated(configDigest);
  }

  /// @inheritdoc IVerifier
  function latestConfigDetails(
    bytes32 configDigest
  ) external view override returns (uint32 blockNumber) {
    VerifierState storage verifierState = s_verifierStates[configDigest];
    return (verifierState.latestConfigBlockNumber);
  }
}
