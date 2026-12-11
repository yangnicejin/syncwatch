export namespace main {
	
	export class Config {
	    server: string;
	    name: string;
	    lastVideo: string;
	    voiceGainPct?: number;
	    ducking?: boolean;
	    micDeviceId?: string;
	    speakerDeviceId?: string;
	
	    static createFrom(source: any = {}) {
	        return new Config(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.server = source["server"];
	        this.name = source["name"];
	        this.lastVideo = source["lastVideo"];
	        this.voiceGainPct = source["voiceGainPct"];
	        this.ducking = source["ducking"];
	        this.micDeviceId = source["micDeviceId"];
	        this.speakerDeviceId = source["speakerDeviceId"];
	    }
	}

}

