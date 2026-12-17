import { DowntimeParams, DowntimeParamsSDKType } from "./params";
import * as _m0 from "protobufjs/minimal";
import { DeepPartial } from "../../helpers";
/** GenesisState defines the blocktime module's genesis state. */

export interface GenesisState {
  params?: DowntimeParams;
  recoveryLockActivation: Uint8Array;
}
/** GenesisState defines the blocktime module's genesis state. */

export interface GenesisStateSDKType {
  params?: DowntimeParamsSDKType;
  recovery_lock_activation: Uint8Array;
}

function createBaseGenesisState(): GenesisState {
  return {
    params: undefined,
    recoveryLockActivation: new Uint8Array()
  };
}

export const GenesisState = {
  encode(message: GenesisState, writer: _m0.Writer = _m0.Writer.create()): _m0.Writer {
    if (message.params !== undefined) {
      DowntimeParams.encode(message.params, writer.uint32(10).fork()).ldelim();
    }

    if (message.recoveryLockActivation.length !== 0) {
      writer.uint32(18).bytes(message.recoveryLockActivation);
    }

    return writer;
  },

  decode(input: _m0.Reader | Uint8Array, length?: number): GenesisState {
    const reader = input instanceof _m0.Reader ? input : new _m0.Reader(input);
    let end = length === undefined ? reader.len : reader.pos + length;
    const message = createBaseGenesisState();

    while (reader.pos < end) {
      const tag = reader.uint32();

      switch (tag >>> 3) {
        case 1:
          message.params = DowntimeParams.decode(reader, reader.uint32());
          break;

        case 2:
          message.recoveryLockActivation = reader.bytes();
          break;

        default:
          reader.skipType(tag & 7);
          break;
      }
    }

    return message;
  },

  fromPartial(object: DeepPartial<GenesisState>): GenesisState {
    const message = createBaseGenesisState();
    message.params = object.params !== undefined && object.params !== null ? DowntimeParams.fromPartial(object.params) : undefined;
    message.recoveryLockActivation = object.recoveryLockActivation ?? new Uint8Array();
    return message;
  }

};